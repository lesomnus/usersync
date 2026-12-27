package roster

import "fmt"

// Folder gives one subdirectory of a group's folder to ANOTHER group to write,
// where it is (usersync#54). It is declared on the group whose folder holds it:
//
//	groups:
//	  - name: public
//	    anonymous: read
//	    folders:
//	      - path: reports      # <groups>/public/reports
//	        group: A           # is root:A, with public's folder mode (2775)
//
// The grant is the folder's own group: A's members write by the group bits,
// everybody else reads by the other bits, and setgid carries A's gid to what is
// made inside. Nothing is mounted. That is the difference from a Share, which
// shows a folder inside the receiving team's own; this one stays at its path.
//
// It is only declared on an `anonymous: read` group. Under a private folder
// (2770) another group cannot pass the parent to reach the subfolder at all —
// that case is a Share — and under `anonymous: write` everybody writes already.
//
// Folders are git-only, as shares are: the overlay cannot carry the key.
type Folder struct {
	// Path is the folder, relative to the declaring group's folder.
	Path string `yaml:"path"`
	// Group is the group that owns it. Naming the declaring group itself takes
	// the folder back: the same hand-over, in the other direction.
	Group string `yaml:"group"`
}

// OwnedFolder is a folder together with the group that declares it.
type OwnedFolder struct {
	Owner string
	Folder
}

// Folders lists every declared folder with its declaring group, in roster order.
func (ro *Roster) Folders() []OwnedFolder {
	var out []OwnedFolder
	for _, g := range ro.Groups {
		for _, f := range g.Folders {
			out = append(out, OwnedFolder{Owner: g.Name, Folder: f})
		}
	}
	return out
}

// validateFolders checks every declared folder. The rules, each a refusal:
//
//   - `path` is a clean relative path, as a share's is (checkShareRel).
//   - `group` is a declared group.
//   - The declaring group is `anonymous: read`: elsewhere the folder either
//     cannot be reached by another group (private) or is written by everyone
//     already (`anonymous: write`).
//   - No two folders of one group nest (the same folder twice included): which
//     group a file inside both belongs to would depend on the order they ran.
//   - A folder does not nest with a folder the group lends, or with a place it
//     receives a share. Handing a folder over walks it, and a walk into an
//     id-mapped mount would change the group of another team's files.
func validateFolders(ro *Roster, groupByName map[string]Group) []error {
	var errs []error
	received := map[string][]OwnedShare{}
	for _, s := range ro.Shares() {
		received[s.To] = append(received[s.To], s)
	}
	for _, g := range ro.Groups {
		if len(g.Folders) > 0 && g.Anonymous != AnonRead {
			level := "not anonymous"
			if g.Anonymous != AnonNone {
				level = fmt.Sprintf("anonymous: %s", g.Anonymous)
			}
			errs = append(errs, fmt.Errorf("group %q declares folders but is %s: a folder owned by another group is only reachable, and only means something, under an `anonymous: read` folder (lend it with `shares` instead)", g.Name, level))
		}
		for i, f := range g.Folders {
			where := fmt.Sprintf("group %q folder %d (path %q)", g.Name, i+1, f.Path)
			pathOK := true
			if err := checkShareRel(f.Path); err != nil {
				errs = append(errs, fmt.Errorf("%s: path %w", where, err))
				pathOK = false
			}
			switch {
			case f.Group == "":
				errs = append(errs, fmt.Errorf("%s: no `group`", where))
			case groupByName[f.Group].Name == "":
				errs = append(errs, fmt.Errorf("%s: group %q is not a group in this roster", where, f.Group))
			}
			if !pathOK {
				continue
			}
			for j := 0; j < i; j++ {
				if o := g.Folders[j]; nests(o.Path, f.Path) {
					errs = append(errs, fmt.Errorf("group %q declares folders %q and %q, which nest — a folder has one group, and not another inside it", g.Name, o.Path, f.Path))
				}
			}
			for _, s := range g.Shares {
				if nests(s.Path, f.Path) {
					errs = append(errs, fmt.Errorf("group %q declares folder %q and lends %q, which nest — a lent folder is shown through an id-mapped mount and is not handed over", g.Name, f.Path, s.Path))
				}
			}
			for _, s := range received[g.Name] {
				if nests(s.At, f.Path) {
					errs = append(errs, fmt.Errorf("group %q declares folder %q and receives a share from %q at %q, which nest — handing the folder over would walk into another team's files", g.Name, f.Path, s.Owner, s.At))
				}
			}
		}
	}
	return errs
}
