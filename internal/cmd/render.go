package cmd

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lesomnus/usersync/internal/cmd/config"
	"github.com/lesomnus/usersync/internal/roster"
	"github.com/lesomnus/xli"
	"github.com/lesomnus/xli/flg"
	"github.com/lesomnus/z"
)

// `usersync render` puts a split roster back together (usersync#42): the base
// (accounts, groups, permissions) plus one member file per group, into the one
// roster.yaml every other command — and every pod — reads. See
// internal/roster/render.go for the format and the rules.
//
// It runs where the files are edited, in CI, not on a server: a pod is handed
// the rendered roster.yaml and never sees the parts. `--check` is the PR gate —
// the committed roster.yaml must be exactly what its sources render to.

func NewCmdRender() *xli.Command {
	return &xli.Command{
		Name:  "render",
		Brief: "merge roster.base.yaml and the per-group member files into one roster.yaml (stdout), or --check one",
		Synop: "Prints roster.base.yaml with each group that has a member file <members>/<group> given a `members` list from it, under a header marking the file generated. " +
			"Everything else in the base is copied byte for byte. The member files and the result are checked as `validate` checks a roster, and nothing is printed unless both pass. " +
			"With --check <roster.yaml>, prints nothing on success and exits non-zero with a diff when the file is not exactly the render.",

		Flags: flg.Flags{
			&flg.String{Name: "base", Brief: "path to roster.base.yaml", Value: z.Ptr("roster.base.yaml")},
			&flg.String{Name: "members", Brief: "directory of member files, one per group, named after it", Value: z.Ptr("rosters")},
			&flg.String{Name: "check", Brief: "compare the render with this roster.yaml instead of printing it; non-zero exit and a diff when they differ"},
			&flg.Switch{Name: "skip-out-of-scope", Brief: "treat out-of-scope entries as warnings, not errors"},
		},

		Handler: xli.OnRun(func(ctx context.Context, cmd *xli.Command, next xli.Next) error {
			c := use_config.Must(ctx)
			if err := applyCommonFlags(cmd, c); err != nil {
				return err
			}
			base, dir := "roster.base.yaml", "rosters"
			if p, ok := flg.Get[string](cmd, "base"); ok && p != "" {
				base = p
			}
			if p, ok := flg.Get[string](cmd, "members"); ok && p != "" {
				dir = p
			}

			out, skipped, err := renderRoster(c, base, dir)
			if err != nil {
				return err
			}
			warnSkipped(cmd, skipped)

			check, _ := flg.Get[string](cmd, "check")
			if check == "" {
				_, err := cmd.Write(out)
				return err
			}
			have, err := os.ReadFile(check)
			if err != nil {
				return z.Err(err, "read %q to check", check)
			}
			if bytes.Equal(have, out) {
				return nil
			}
			from := fmt.Sprintf("render of %s and %s/", base, filepath.Clean(dir))
			if _, err := fmt.Fprint(cmd, unifiedDiff(check, from, have, out, 3, 80)); err != nil {
				return err
			}
			return fmt.Errorf("%s is not the %s; render it again: usersync render --base %s --members %s > %s", check, from, base, dir, check)
		}),
	}
}

// renderRoster renders and then holds the result to what `validate` holds a
// roster to: strict load, Validate under the config's id ranges and scope
// policy, and the views check. Not the live overlay: that is merged on the
// server, over whatever roster.yaml it was given, and is no part of this file.
func renderRoster(c *config.Config, base, dir string) ([]byte, []roster.Skipped, error) {
	out, err := roster.RenderDir(base, dir)
	if err != nil {
		return nil, nil, err
	}
	ro, err := roster.Load(bytes.NewReader(out))
	if err != nil {
		return nil, nil, z.Err(err, "the rendered roster does not load")
	}
	policy, err := c.Policy()
	if err != nil {
		return nil, nil, err
	}
	skipped, err := ro.Validate(c.Classifier(), policy)
	if err != nil {
		return nil, nil, z.Err(err, "the rendered roster is invalid")
	}
	if err := checkViews(ro, c); err != nil {
		return nil, nil, z.Err(err, "the rendered roster is invalid")
	}
	return out, skipped, nil
}

// unifiedDiff is a short unified diff of a (named aName) against b: hunks with
// ctx lines of context, cut off after limit lines of hunk body. It is for a
// person reading a CI log, not for patch(1).
func unifiedDiff(aName, bName string, a, b []byte, ctx, limit int) string {
	al, bl := splitLines(a), splitLines(b)
	es := editScript(al, bl)

	var sb strings.Builder
	fmt.Fprintf(&sb, "--- %s\n+++ %s\n", aName, bName)
	// apos/bpos: lines of a and b before edit i.
	apos, bpos := make([]int, len(es)+1), make([]int, len(es)+1)
	for i, e := range es {
		apos[i+1], bpos[i+1] = apos[i], bpos[i]
		if e.op != '+' {
			apos[i+1]++
		}
		if e.op != '-' {
			bpos[i+1]++
		}
	}

	printed, hunks := 0, 0
	for i := 0; i < len(es); {
		for i < len(es) && es[i].op == ' ' {
			i++
		}
		if i == len(es) {
			break
		}
		// A hunk runs from ctx lines before its first change to ctx lines after
		// its last, taking in any change no more than 2*ctx lines on.
		start, end := max(i-ctx, 0), i
		for {
			for end < len(es) && es[end].op != ' ' {
				end++
			}
			k := end
			for k < len(es) && es[k].op == ' ' && k-end < 2*ctx {
				k++
			}
			if k < len(es) && es[k].op != ' ' {
				end = k
				continue
			}
			break
		}
		stop := min(len(es), end+ctx)
		hunks++
		fmt.Fprintf(&sb, "@@ -%d,%d +%d,%d @@\n", apos[start]+1, apos[stop]-apos[start], bpos[start]+1, bpos[stop]-bpos[start])
		for k := start; k < stop; k++ {
			if printed == limit {
				rest := 0
				for _, e := range es[k:] {
					if e.op != ' ' {
						rest++
					}
				}
				fmt.Fprintf(&sb, "... %d more changed lines not shown\n", rest)
				return sb.String()
			}
			e := es[k]
			sb.WriteByte(e.op)
			sb.WriteString(e.text)
			sb.WriteByte('\n')
			printed++
		}
		i = stop
	}
	if hunks == 0 {
		sb.WriteString("(the lines are the same; the files differ in line endings or the final newline)\n")
	}
	return sb.String()
}

func splitLines(b []byte) []string {
	s := string(b)
	s = strings.TrimSuffix(s, "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

type edit struct {
	op   byte // ' ' same, '-' only in a, '+' only in b
	text string
}

// editScript is a line diff by longest common subsequence, over what is left
// once the common head and tail are set aside. Past a size where the table
// would be large it gives up on alignment and shows the middle as replaced,
// which is still a correct (if blunt) answer.
func editScript(a, b []string) []edit {
	pre := 0
	for pre < len(a) && pre < len(b) && a[pre] == b[pre] {
		pre++
	}
	suf := 0
	for suf < len(a)-pre && suf < len(b)-pre && a[len(a)-1-suf] == b[len(b)-1-suf] {
		suf++
	}
	var out []edit
	for _, l := range a[:pre] {
		out = append(out, edit{' ', l})
	}
	am, bm := a[pre:len(a)-suf], b[pre:len(b)-suf]
	n, m := len(am), len(bm)
	if n*m > 4_000_000 {
		for _, l := range am {
			out = append(out, edit{'-', l})
		}
		for _, l := range bm {
			out = append(out, edit{'+', l})
		}
	} else {
		lcs := make([][]int32, n+1)
		for i := range lcs {
			lcs[i] = make([]int32, m+1)
		}
		for i := n - 1; i >= 0; i-- {
			for j := m - 1; j >= 0; j-- {
				if am[i] == bm[j] {
					lcs[i][j] = lcs[i+1][j+1] + 1
				} else {
					lcs[i][j] = max(lcs[i+1][j], lcs[i][j+1])
				}
			}
		}
		i, j := 0, 0
		for i < n && j < m {
			switch {
			case am[i] == bm[j]:
				out = append(out, edit{' ', am[i]})
				i, j = i+1, j+1
			case lcs[i+1][j] >= lcs[i][j+1]:
				out = append(out, edit{'-', am[i]})
				i++
			default:
				out = append(out, edit{'+', bm[j]})
				j++
			}
		}
		for ; i < n; i++ {
			out = append(out, edit{'-', am[i]})
		}
		for ; j < m; j++ {
			out = append(out, edit{'+', bm[j]})
		}
	}
	for _, l := range a[len(a)-suf:] {
		out = append(out, edit{' ', l})
	}
	return out
}
