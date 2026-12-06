// yamltree prints a bounded directory tree as valid YAML.
// Build with: GO111MODULE=off go build -o yamltree.exe .
package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
)

const defaultDepth = 8
const defaultMaxEntries = 40

type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }
func (s *stringList) Set(value string) error {
	for _, item := range strings.Split(value, ",") {
		if item = strings.TrimSpace(item); item != "" {
			*s = append(*s, filepath.ToSlash(item))
		}
	}
	return nil
}

type options struct {
	root                           string
	format, color                  string
	colorEnabled                   bool
	maxDepth, maxEntries, maxNodes int
	gitignore, hidden              bool
	includes, excludes             stringList
	out, err                       io.Writer
}
type ignoreRule struct {
	base                      string
	negate, dirOnly, anchored bool
	regex                     *regexp.Regexp
}
type walker struct {
	opts             options
	visited          int
	rootRules        []ignoreRule
	hadError, halted bool
}

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("yamltree", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var o options
	fs.StringVar(&o.format, "format", "yaml", "output format: yaml or tree")
	fs.StringVar(&o.color, "color", "auto", "tree color: auto, always, or never")
	fs.IntVar(&o.maxDepth, "depth", defaultDepth, "maximum depth; 0=root only, -1=unlimited")
	fs.IntVar(&o.maxEntries, "max-entries", defaultMaxEntries, "maximum entries per directory; 0=unlimited")
	fs.IntVar(&o.maxEntries, "omit", defaultMaxEntries, "alias for --max-entries")
	fs.IntVar(&o.maxNodes, "max-nodes", 0, "global traversal budget including root and include candidates; 0=unlimited")
	fs.BoolVar(&o.gitignore, "gitignore", true, "honor .gitignore files")
	fs.BoolVar(&o.hidden, "hidden", true, "include dotfiles and hidden entries")
	fs.Var(&o.includes, "include", "include glob; repeat or comma-separate")
	fs.Var(&o.includes, "includes", "alias for --include")
	fs.Var(&o.excludes, "exclude", "exclude glob; repeat or comma-separate")
	fs.Var(&o.excludes, "excludes", "alias for --exclude")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: yamltree [options] [path]")
		fmt.Fprintln(stderr, "\nPrint a bounded directory tree for agents or humans.")
		fmt.Fprintln(stderr, "YAML is the stable default; --format=tree enables a human view.\nDiagnostics always go to stderr.\n\nOptions:")
		fs.PrintDefaults()
		fmt.Fprintln(stderr, "\nGlobs: * matches one segment; ** crosses directories.")
		fmt.Fprintln(stderr, "Examples:")
		fmt.Fprintln(stderr, "  yamltree")
		fmt.Fprintln(stderr, "  yamltree --depth 4 --max-entries 25 D:\\work\\project")
		fmt.Fprintln(stderr, "  yamltree --include \"**/*.go\" --exclude vendor")
		fmt.Fprintln(stderr, "  yamltree --format tree --color auto")
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 1 {
		fmt.Fprintln(stderr, "yamltree: expected at most one path")
		return 2
	}
	if o.format != "yaml" && o.format != "tree" {
		fmt.Fprintln(stderr, "yamltree: --format must be yaml or tree")
		return 2
	}
	if o.color != "auto" && o.color != "always" && o.color != "never" {
		fmt.Fprintln(stderr, "yamltree: --color must be auto, always, or never")
		return 2
	}
	if o.format == "yaml" && o.color == "always" {
		fmt.Fprintln(stderr, "yamltree: --color=always is incompatible with --format=yaml")
		return 2
	}
	if o.maxDepth < -1 {
		fmt.Fprintln(stderr, "yamltree: --depth must be -1 or greater")
		return 2
	}
	if o.maxEntries < 0 {
		fmt.Fprintln(stderr, "yamltree: --max-entries must be 0 or greater")
		return 2
	}
	if o.maxNodes < 0 {
		fmt.Fprintln(stderr, "yamltree: --max-nodes must be 0 or greater")
		return 2
	}
	o.root = "."
	if fs.NArg() == 1 {
		o.root = fs.Arg(0)
	}
	o.out, o.err = stdout, stderr
	o.colorEnabled = o.format == "tree" && (o.color == "always" || (o.color == "auto" && isTerminal(stdout)))
	root, err := filepath.Abs(o.root)
	if err != nil {
		fmt.Fprintf(stderr, "yamltree: resolve path: %v\n", err)
		return 1
	}
	info, err := os.Stat(root)
	if err != nil {
		fmt.Fprintf(stderr, "yamltree: %s: %v\n", root, err)
		return 1
	}
	if !info.IsDir() {
		fmt.Fprintf(stderr, "yamltree: %s is not a directory\n", root)
		return 1
	}
	w := &walker{opts: o, visited: 1}
	for _, p := range o.excludes {
		r, err := compileRule("", p, true)
		if err != nil {
			fmt.Fprintf(stderr, "yamltree: invalid exclude %q: %v\n", p, err)
			return 2
		}
		w.rootRules = append(w.rootRules, r)
	}
	name := filepath.Base(root)
	if name == "." || name == string(filepath.Separator) {
		name = root
	}
	rootNode := node{name: name, kind: "dir"}
	w.scan(&rootNode, root, "", 0, w.rootRules)
	if o.format == "tree" {
		w.tree(&rootNode, "", "", "")
	} else {
		w.yaml(&rootNode, 0)
	}
	if w.hadError {
		return 1
	}
	return 0
}

func sortEntries(entries []os.DirEntry) {
	sort.SliceStable(entries, func(i, j int) bool {
		a, b := entries[i].Name(), entries[j].Name()
		if runtime.GOOS == "windows" {
			la, lb := strings.ToLower(a), strings.ToLower(b)
			if la != lb {
				return la < lb
			}
		}
		return a < b
	})
}

func entryKind(path string, _ os.DirEntry) (kind, target string, err error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "error", "", err
	}
	mode := info.Mode()
	switch {
	case mode&os.ModeSymlink != 0:
		target, err = os.Readlink(path)
		return "symlink", target, err
	case runtime.GOOS == "windows" && mode&os.ModeIrregular != 0:
		// Go marks junctions as irregular on recent Windows builds.
		if target, err := os.Readlink(path); err == nil {
			return "symlink", target, nil
		}
		return "special", "", nil
	case mode.IsDir():
		return "dir", "", nil
	case mode.IsRegular():
		return "file", "", nil
	case mode&os.ModeNamedPipe != 0:
		return "pipe", "", nil
	case mode&os.ModeSocket != 0:
		return "socket", "", nil
	case mode&os.ModeDevice != 0:
		return "device", "", nil
	default:
		return "special", "", nil
	}
}

func humanName(value string) string {
	quoted := strconv.Quote(value)
	return quoted[1 : len(quoted)-1]
}

func (w *walker) decorate(value, kind string) string {
	if !w.opts.colorEnabled {
		return value
	}
	code := map[string]string{"dir": "1;34", "symlink": "36", "special": "35", "error": "31", "dim": "2"}[kind]
	if code == "" {
		return value
	}
	return "\x1b[" + code + "m" + value + "\x1b[0m"
}

type node struct {
	name, kind, target, status, detail string
	children                           []node
	omitted                            int
	next                               string // First relative path not visited under the global budget.
}

func (w *walker) scan(n *node, path, rel string, depth int, rules []ignoreRule) {
	if depth == w.opts.maxDepth {
		n.status = "depth_limit"
		return
	}
	if w.opts.maxNodes > 0 && w.visited >= w.opts.maxNodes {
		n.status = "node_limit"
		w.halted = true
		return
	}
	if w.opts.gitignore {
		loaded, err := loadGitignore(path, rel)
		if err != nil {
			n.status = "ignore_error"
			n.detail = err.Error()
			w.report(rel, err)
			return
		}
		rules = append(rules[:len(rules):len(rules)], loaded...)
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		n.status = "unreadable"
		n.detail = err.Error()
		w.report(rel, err)
		return
	}
	sortEntries(entries)
	for _, e := range entries {
		name := e.Name()
		childRel := joinSlash(rel, name)
		if (!w.opts.hidden && strings.HasPrefix(name, ".")) || ignoredBy(childRel, e.IsDir(), rules) {
			continue
		}
		matched := w.included(childRel, name, e.IsDir())
		if !matched && !e.IsDir() {
			continue
		}
		full := w.opts.maxEntries > 0 && len(n.children) >= w.opts.maxEntries
		if full && matched {
			n.omitted++
			continue
		}
		if w.opts.maxNodes > 0 && w.visited >= w.opts.maxNodes {
			w.halted = true
			n.next = childRel
			return
		}
		w.visited++
		p := filepath.Join(path, name)
		kind, target, err := entryKind(p, e)
		child := node{name: name, kind: kind, target: target}
		if err != nil {
			child.kind = "error"
			child.detail = err.Error()
			w.report(childRel, err)
		} else if kind == "dir" {
			w.scan(&child, p, childRel, depth+1, rules)
			if !matched && len(child.children) == 0 && child.next == "" && (child.status == "" || child.status == "depth_limit") {
				continue
			}
		}
		if full {
			n.omitted++
			if w.halted {
				n.next = childRel
				return
			}
			continue
		}
		n.children = append(n.children, child)
		if w.halted {
			return
		}
	}
}

func (w *walker) yaml(n *node, depth int) {
	prefix := strings.Repeat("  ", depth)
	if depth > 0 {
		prefix += "- "
	}
	out := w.opts.out
	fmt.Fprint(out, prefix, yamlString(n.name))
	switch {
	case n.kind == "file":
		fmt.Fprintln(out)
	case n.kind != "dir" || n.status != "":
		fmt.Fprintf(out, ": {type: %s", yamlString(n.kind))
		if n.status != "" {
			fmt.Fprintf(out, ", status: %s", yamlString(n.status))
		}
		if n.kind == "symlink" {
			fmt.Fprintf(out, ", target: %s", yamlString(n.target))
		}
		if n.detail != "" {
			fmt.Fprintf(out, ", error: %s", yamlString(n.detail))
		}
		fmt.Fprintln(out, "}")
	default:
		if len(n.children) == 0 && n.next == "" {
			fmt.Fprintln(out, ": []")
			return
		}
		fmt.Fprintln(out, ":")
		for i := range n.children {
			w.yaml(&n.children[i], depth+1)
		}
		if n.next != "" {
			fmt.Fprintf(out, "%s- {type: yamltree_limit, status: node_limit, next: %s}\n", strings.Repeat("  ", depth+1), yamlString(n.next))
		}
		if n.omitted > 0 {
			fmt.Fprintf(out, "%s# %d entries omitted (limit: %d)\n", strings.Repeat("  ", depth+1), n.omitted, w.opts.maxEntries)
		}
	}
}

func (w *walker) tree(n *node, prefix, branch, childPrefix string) {
	label := humanName(n.name)
	switch n.kind {
	case "dir":
		label += "/"
	case "file":
	case "symlink":
		label += "@ -> " + humanName(n.target)
	default:
		label += " [" + n.kind + "]"
	}
	if n.status != "" {
		label += " [" + n.status + "]"
	}
	if n.detail != "" {
		label += " " + humanName(n.detail)
	}
	colorKind := n.kind
	if n.status == "unreadable" || n.status == "ignore_error" {
		colorKind = "error"
	} else if n.kind == "pipe" || n.kind == "device" || n.kind == "socket" {
		colorKind = "special"
	}
	fmt.Fprintln(w.opts.out, prefix+branch+w.decorate(label, colorKind))
	var notes []string
	if n.omitted > 0 {
		notes = append(notes, fmt.Sprintf("[… %d entries omitted]", n.omitted))
	}
	if n.next != "" {
		notes = append(notes, "[node limit at "+humanName(n.next)+"]")
	}
	for i := 0; i < len(n.children)+len(notes); i++ {
		branch, ext := "├── ", "│   "
		if i+1 == len(n.children)+len(notes) {
			branch, ext = "└── ", "    "
		}
		if i < len(n.children) {
			w.tree(&n.children[i], childPrefix, branch, childPrefix+ext)
		} else {
			fmt.Fprintln(w.opts.out, childPrefix+branch+w.decorate(notes[i-len(n.children)], "dim"))
		}
	}
}

func (w *walker) included(rel, name string, isDir bool) bool {
	if len(w.opts.includes) == 0 {
		return true
	}
	for _, p := range w.opts.includes {
		if globMatch(p, rel, name) {
			return true
		}
	}
	return false
}
func (w *walker) report(rel string, err error) {
	w.hadError = true
	if rel == "" {
		rel = "."
	}
	fmt.Fprintf(w.opts.err, "yamltree: %s: %s\n", humanName(rel), humanName(err.Error()))
}

func loadGitignore(absDir, relDir string) ([]ignoreRule, error) {
	f, err := os.Open(filepath.Join(absDir, ".gitignore"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var rules []ignoreRule
	s := bufio.NewScanner(f)
	for s.Scan() {
		line := strings.TrimSuffix(s.Text(), "\r")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "\\#") || strings.HasPrefix(line, "\\!") {
			line = line[1:]
		}
		r, e := compileRule(relDir, line, false)
		if e != nil {
			return nil, fmt.Errorf("%s: %w", filepath.Join(absDir, ".gitignore"), e)
		}
		rules = append(rules, r)
	}
	return rules, s.Err()
}
func compileRule(base, value string, commandLine bool) (ignoreRule, error) {
	r := ignoreRule{base: filepath.ToSlash(strings.Trim(base, "/"))}
	if strings.HasPrefix(value, "!") {
		r.negate = true
		value = value[1:]
	}
	value = filepath.ToSlash(value)
	r.dirOnly = strings.HasSuffix(value, "/")
	value = strings.TrimSuffix(value, "/")
	r.anchored = strings.HasPrefix(value, "/")
	value = strings.TrimPrefix(value, "/")
	if value == "" {
		return r, errors.New("empty pattern")
	}
	prefix := ""
	if r.base != "" {
		prefix = regexp.QuoteMeta(r.base) + "/"
	}
	body := globRegex(value)
	var expr string
	if r.anchored || strings.Contains(value, "/") {
		expr = "^" + prefix + body + "(?:/.*)?$"
	} else if commandLine {
		expr = "(?:^|/)" + body + "(?:/.*)?$"
	} else {
		expr = "^" + prefix + "(?:.*/)?" + body + "(?:/.*)?$"
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return r, err
	}
	r.regex = re
	return r, nil
}
func ignoredBy(rel string, isDir bool, rules []ignoreRule) bool {
	rel = filepath.ToSlash(rel)
	ignored := false
	for _, r := range rules {
		if r.dirOnly && !isDir && strings.Count(strings.TrimPrefix(rel, r.base), "/") == 0 {
			continue
		}
		if r.regex.MatchString(rel) {
			ignored = !r.negate
		}
	}
	return ignored
}
func globMatch(pattern, rel, name string) bool {
	pattern = filepath.ToSlash(strings.TrimSpace(pattern))
	target := rel
	if !strings.Contains(pattern, "/") {
		target = name
	}
	re, err := regexp.Compile("^" + globRegex(strings.TrimPrefix(pattern, "/")) + "$")
	return err == nil && re.MatchString(target)
}
func globRegex(p string) string {
	var b strings.Builder
	for i := 0; i < len(p); i++ {
		switch p[i] {
		case '*':
			if i+1 < len(p) && p[i+1] == '*' {
				i++
				if i+1 < len(p) && p[i+1] == '/' {
					i++
					b.WriteString("(?:.*/)?")
				} else {
					b.WriteString(".*")
				}
			} else {
				b.WriteString("[^/]*")
			}
		case '?':
			b.WriteString("[^/]")
		case '[':
			end := strings.IndexByte(p[i+1:], ']')
			if end < 0 {
				b.WriteString("\\[")
				continue
			}
			end += i + 1
			class := p[i+1 : end]
			if strings.HasPrefix(class, "!") {
				class = "^" + class[1:]
			}
			b.WriteByte('[')
			b.WriteString(class)
			b.WriteByte(']')
			i = end
		default:
			b.WriteString(regexp.QuoteMeta(p[i : i+1]))
		}
	}
	return b.String()
}
func yamlString(v string) string { return strconv.Quote(v) }
func joinSlash(dir, name string) string {
	if dir == "" {
		return filepath.ToSlash(name)
	}
	return strings.TrimSuffix(filepath.ToSlash(dir), "/") + "/" + filepath.ToSlash(name)
}
