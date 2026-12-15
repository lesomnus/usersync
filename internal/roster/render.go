package roster

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/goccy/go-yaml/ast"
)

// A roster split in two, put back together (usersync#42).
//
// roster.yaml is one file, so whoever may change a team's membership may also
// change every account and uid in it, under the same review. Splitting it lets
// each part have its own owner (CODEOWNERS works per file):
//
//	roster.base.yaml   accounts, uids, profiles, groups and gids, owners, readers,
//	                   shares, every permission-like field — the central part
//	rosters/<group>    that group's members, one account name per line
//	roster.yaml        render(base, rosters/) — the only file a pod reads
//
// A member file can only say who is in one group: its format has no place to put
// anything else. Every reader of roster.yaml is unchanged, and so is its format —
// the rendered file is an ordinary roster with no new key — so the split costs
// nothing at run time and can be undone by committing roster.yaml as the source
// again.
//
// The base is copied, not reprinted. Everything outside the inserted `members`
// is the base byte for byte: its comments, its blank lines, and the alignment
// people put inside `{ name: rl,   gid: 10014 }`. Reprinting through goccy's AST
// (edit.go) would have normalised every flow mapping and realigned every inline
// comment on the first render; here the AST only says WHERE each group starts
// and ends, and the edit is made to the bytes. Since that is a hand-made edit
// of YAML, Render reloads its output and refuses it unless it declares exactly
// the base plus the member lists.
//
// Members take the style of the group entry they go into. A `{ … }` group gets
// `members: [a, b]` before its closing brace, which keeps a one-line group on
// one line. A block group gets a block list, one name per line, in file order —
// the layout of the member file itself, so a membership change is one changed
// line in roster.yaml's diff however long the team is.

// onlyMemberFiles says what belongs in the member directory, for messages.
func onlyMemberFiles(dir string) string {
	return "only member files belong in " + dir + ": one per declared group, named exactly after it, with no extension and no subdirectories"
}

// MemberFile is one group's members, read from the file named after the group.
type MemberFile struct {
	// Group is the file's name: the group whose members it lists.
	Group string
	// Path is where it was read from, for messages.
	Path string
	// Members are the names in the order the file lists them.
	Members []string
	// Lines is the line each member is on, for messages.
	Lines []int
	// Err is what is wrong with the file itself: a line that is not a valid
	// name, a name listed twice, or an entry that is not a readable regular
	// file. Members still holds what could be read, so that Render reports the
	// rest in the same run.
	Err error

	// notFile is an entry that is not a member file at all (a directory, a
	// link), which Render reports and otherwise passes over.
	notFile bool
}

// ParseMemberFile reads a member file: one account name per line. Whitespace
// around a name is ignored, and so are blank lines and lines starting with `#`.
//
// It checks what can be checked without the base — that each line is a valid
// name, and that no name is listed twice — and leaves the answer in Err. Whether
// a name is a declared user is Render's question.
func ParseMemberFile(path string, src []byte) *MemberFile {
	mf := &MemberFile{Group: filepath.Base(path), Path: path}
	var errs []error
	first := map[string]int{}
	for i, raw := range strings.Split(string(src), "\n") {
		n := i + 1
		name := strings.TrimSpace(raw)
		if name == "" || strings.HasPrefix(name, "#") {
			continue
		}
		if !validName(name) {
			errs = append(errs, fmt.Errorf("%s:%d: %q is not a valid name (must match %s); write one name per line, comments on lines of their own", path, n, name, NamePattern))
			continue
		}
		if at, ok := first[name]; ok {
			errs = append(errs, fmt.Errorf("%s:%d: %q is listed twice (first on line %d)", path, n, name, at))
			continue
		}
		first[name] = n
		mf.Members = append(mf.Members, name)
		mf.Lines = append(mf.Lines, n)
	}
	mf.Err = errors.Join(errs...)
	return mf
}

// ReadMemberDir reads every entry of dir as a member file. The error is about
// the directory; what is wrong with an entry is in that entry's Err.
//
// The directory must exist: a misspelt path would otherwise render a roster
// with every moved team emptied — a roster that validates. Anything in it that
// is not a regular file is an error rather than skipped, as is (in Render) a
// file named after no group: a README or a stray `.orig` in there is far more
// likely a mistake than something to ignore.
func ReadMemberDir(dir string) ([]*MemberFile, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read member directory: %w", err)
	}
	var files []*MemberFile
	for _, e := range entries {
		path := filepath.Join(dir, e.Name())
		bad := func(err error) {
			files = append(files, &MemberFile{Group: e.Name(), Path: path, Err: err, notFile: true})
		}
		switch {
		case e.IsDir():
			bad(fmt.Errorf("%s: is a directory; %s", path, onlyMemberFiles(dir)))
			continue
		case !e.Type().IsRegular():
			bad(fmt.Errorf("%s: not a regular file; %s", path, onlyMemberFiles(dir)))
			continue
		}
		src, err := os.ReadFile(path)
		if err != nil {
			bad(err)
			continue
		}
		files = append(files, ParseMemberFile(path, src))
	}
	return files, nil
}

// renderedMark starts every rendered roster.
const renderedMark = "# Generated by `usersync render`"

// IsRendered reports whether src is a roster that Render produced, by its
// header.
func IsRendered(src []byte) bool { return bytes.HasPrefix(src, []byte(renderedMark)) }

// renderedHeader names the sources by their base names only, so that the bytes
// do not depend on how a path was spelt (`rosters`, `./rosters/`, an absolute
// path) — the same inputs render the same file from any working directory.
func renderedHeader(basePath, dir, nl string) string {
	base := filepath.Base(basePath)
	members := filepath.Base(filepath.Clean(dir)) + "/"
	return strings.Join([]string{
		renderedMark + " from " + base + " and " + members + ". Do not edit it:",
		"# change " + base + " (accounts, groups, permissions) or " + members + "<group> (that",
		"# group's members, one per line), then render again.",
		"",
		"",
	}, nl)
}

// RenderDir reads the base and the member directory and renders them.
func RenderDir(basePath, dir string) ([]byte, error) {
	base, err := os.ReadFile(basePath)
	if err != nil {
		return nil, fmt.Errorf("read base: %w", err)
	}
	files, err := ReadMemberDir(dir)
	if err != nil {
		return nil, err
	}
	return Render(base, basePath, files, dir)
}

// Render returns the base with each member file's names as its group's
// `members`, under a header that says the result is generated.
//
// It refuses, naming the file (and line), a member file for a group the base
// does not declare, one for an `all` group, one for a group that also has
// `members` in the base, and a name the base does not declare as a user. Every
// problem is reported, not only the first. What it does not do is validate the
// result against a config (id ranges, views): that is the caller's, as it is
// for any roster.
func Render(base []byte, basePath string, files []*MemberFile, dir string) ([]byte, error) {
	if IsRendered(base) {
		return nil, fmt.Errorf("%s is a rendered roster (it starts with the generated header); render from the base it was made from", basePath)
	}
	ro, err := Load(bytes.NewReader(base))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", basePath, err)
	}
	doc, err := ParseDocument(base)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", basePath, err)
	}

	groups := map[string]Group{}
	for _, g := range ro.Groups {
		if _, ok := groups[g.Name]; !ok {
			groups[g.Name] = g
		}
	}
	users := map[string]bool{}
	for _, u := range ro.Users {
		users[u.Name] = true
	}

	var (
		errs []error
		fill = map[*ast.MappingNode]*MemberFile{}
	)
	files = slices.Clone(files)
	slices.SortFunc(files, func(a, b *MemberFile) int { return strings.Compare(a.Path, b.Path) })
	for _, f := range files {
		if f.Err != nil {
			errs = append(errs, f.Err)
		}
		if f.notFile {
			continue
		}
		g, ok := groups[f.Group]
		if !ok {
			errs = append(errs, fmt.Errorf("%s: no group %q is declared in %s; %s", f.Path, f.Group, basePath, onlyMemberFiles(dir)))
			continue
		}
		if g.All.IsSet() {
			errs = append(errs, fmt.Errorf("%s: group %q is an `all` group (all: %s), whose members are a cohort; it cannot have a member file", f.Path, f.Group, allString(g.All)))
			continue
		}
		node, err := doc.groupNode(f.Group)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: group %q: %w", f.Path, f.Group, err))
			continue
		}
		if kv, _, _ := membersOf(node); kv != nil {
			errs = append(errs, fmt.Errorf("%s: group %q also has `members` in %s; a group's members are listed in one place, so remove them from the base", f.Path, f.Group, basePath))
			continue
		}
		for i, m := range f.Members {
			if !users[m] {
				errs = append(errs, fmt.Errorf("%s:%d: %q is not a user declared in %s", f.Path, f.Lines[i], m, basePath))
			}
		}
		fill[node] = f
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}

	nl := "\n"
	if bytes.Contains(base, []byte("\r\n")) {
		nl = "\r\n"
	}
	src := base
	if len(src) > 0 && !bytes.HasSuffix(src, []byte("\n")) {
		src = append(slices.Clip(src), nl...)
	}
	ins, err := doc.memberInsertions(src, fill, nl)
	if err != nil {
		return nil, err
	}
	// Back to front, so each offset still points where it was computed.
	slices.SortStableFunc(ins, func(a, b insertion) int { return b.at - a.at })
	body := slices.Clone(src)
	for _, in := range ins {
		body = slices.Insert(body, in.at, []byte(in.text)...)
	}
	out := append([]byte(renderedHeader(basePath, dir, nl)), body...)

	// The edit above was made to bytes, so prove it says what was meant: the
	// output must decode to the base with exactly these member lists, and to
	// nothing else.
	want := ro
	for _, f := range fill {
		for i := range want.Groups {
			if want.Groups[i].Name == f.Group {
				want.Groups[i].Members = f.Members
				break
			}
		}
	}
	const simplify = "write the groups that have member files as one `{ … }` line or in plain block style"
	got, err := Load(bytes.NewReader(out))
	if err != nil {
		return nil, fmt.Errorf("%w: rendering %s made a roster that does not load (%v); %s", ErrNotEditable, basePath, err, simplify)
	}
	if g := differingGroups(got, want); g != nil || !sameDeclaration(got, want) {
		return nil, fmt.Errorf("%w: rendering %s did not come out as the base plus its member files (groups %q); %s", ErrNotEditable, basePath, g, simplify)
	}
	return out, nil
}

func allString(a All) string {
	if a.Everyone {
		return "true"
	}
	return a.Profile
}

// sameDeclaration compares two rosters, taking an empty member list and an
// absent one as the same (`members: []` and no key decode differently).
func sameDeclaration(a, b *Roster) bool {
	return reflect.DeepEqual(normMembers(a), normMembers(b))
}

// differingGroups names the groups, by position, that two rosters declare
// differently.
func differingGroups(a, b *Roster) []string {
	a, b = normMembers(a), normMembers(b)
	var out []string
	for i := range max(len(a.Groups), len(b.Groups)) {
		switch {
		case i >= len(a.Groups):
			out = append(out, b.Groups[i].Name)
		case i >= len(b.Groups) || !reflect.DeepEqual(a.Groups[i], b.Groups[i]):
			out = append(out, a.Groups[i].Name)
		}
	}
	return out
}

func normMembers(ro *Roster) *Roster {
	c := *ro
	c.Groups = slices.Clone(ro.Groups)
	for i := range c.Groups {
		if len(c.Groups[i].Members) == 0 {
			c.Groups[i].Members = nil
		}
	}
	return &c
}

type insertion struct {
	at   int
	text string
}

// memberInsertions works out, for each group to fill, what to insert where.
// src is the base, ending in a newline.
func (d *Document) memberInsertions(src []byte, fill map[*ast.MappingNode]*MemberFile, nl string) ([]insertion, error) {
	lines := bytes.SplitAfter(src, []byte("\n"))
	starts := make([]int, len(lines)+1)
	for i, l := range lines {
		starts[i+1] = starts[i] + len(l)
	}
	// offset turns a token's line and column (1-based, counted in runes) into
	// a byte offset in src.
	offset := func(line, col int) int {
		if line < 1 || line > len(lines) {
			return -1
		}
		l := lines[line-1]
		i := 0
		for c := 1; c < col; c++ {
			if i >= len(l) {
				return -1
			}
			_, n := utf8.DecodeRune(l[i:])
			i += n
		}
		return starts[line-1] + i
	}
	ignorable := func(line int) bool {
		t := bytes.TrimSpace(lines[line-1])
		return len(t) == 0 || t[0] == '#'
	}

	var out []insertion
	for i, entry := range d.groups.Values {
		m, ok := entry.(*ast.MappingNode)
		if !ok {
			continue
		}
		f, ok := fill[m]
		if !ok {
			continue
		}
		if len(m.Values) == 0 {
			return nil, fmt.Errorf("%w: group %q has no keys", ErrNotEditable, f.Group)
		}

		if m.IsFlowStyle {
			// `{ name: rl, gid: 10014 }`: right after the last entry, before
			// whatever space precedes the brace.
			end := m.End
			at := -1
			if end != nil && end.Position != nil {
				at = offset(end.Position.Line, end.Position.Column)
			}
			if at < 0 || at >= len(src) || src[at] != '}' {
				return nil, fmt.Errorf("%w: cannot find where group %q's `{ … }` ends", ErrNotEditable, f.Group)
			}
			for at > 0 && isYAMLSpace(src[at-1]) {
				at--
			}
			sep := ", "
			if at > 0 && src[at-1] == ',' { // a trailing comma: `{ name: rl, gid: 1, }`
				sep = " "
			}
			out = append(out, insertion{at, sep + "members: " + flowList(f.Members)})
			continue
		}

		// A block group: a new key after its last line of content. That is the
		// last line before the next entry (or the next top-level key, or the end)
		// that is not blank and not a comment — a comment just above the next
		// entry is that entry's, and stays with it.
		key := m.Values[0].Key.GetToken().Position
		next := len(lines) + 1
		if i+1 < len(d.groups.Values) {
			next = d.groups.Values[i+1].GetToken().Position.Line
			if i+1 < len(d.groups.Entries) && d.groups.Entries[i+1].Start != nil {
				next = d.groups.Entries[i+1].Start.Position.Line
			}
		} else if l := d.afterGroupsLine(); l > 0 {
			next = l
		}
		last := next - 1
		for last > key.Line && ignorable(last) {
			last--
		}
		if last < key.Line || last > len(lines) {
			return nil, fmt.Errorf("%w: cannot find where group %q ends", ErrNotEditable, f.Group)
		}
		out = append(out, insertion{starts[last], blockList(strings.Repeat(" ", key.Column-1), f.Members, nl)})
	}
	return out, nil
}

// afterGroupsLine is the line of the first top-level key after `groups`, or 0
// when `groups` is the last.
func (d *Document) afterGroupsLine() int {
	body := d.file.Docs[0].Body.(*ast.MappingNode)
	for i, kv := range body.Values {
		if kv.Value == d.groups && i+1 < len(body.Values) {
			return body.Values[i+1].Key.GetToken().Position.Line
		}
	}
	return 0
}

func isYAMLSpace(b byte) bool { return b == ' ' || b == '\t' || b == '\n' || b == '\r' }

func flowList(names []string) string {
	q := make([]string, len(names))
	for i, n := range names {
		q[i] = memberScalar(n)
	}
	return "[" + strings.Join(q, ", ") + "]"
}

func blockList(indent string, names []string, nl string) string {
	if len(names) == 0 {
		return indent + "members: []" + nl
	}
	var b strings.Builder
	b.WriteString(indent + "members:" + nl)
	for _, n := range names {
		b.WriteString(indent + "  - " + memberScalar(n) + nl)
	}
	return b.String()
}

// memberScalar writes a valid name as YAML. Every valid name is a plain scalar
// except the few that YAML reads as something else: `null` decodes to an empty
// string, and a YAML 1.1 reader takes `yes`/`no`/`on`/`off`/`y`/`n` for booleans.
func memberScalar(name string) string {
	switch name {
	case "null", "true", "false", "yes", "no", "on", "off", "y", "n":
		return `"` + name + `"`
	}
	return name
}
