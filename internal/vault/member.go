package vault

import "github.com/braedonsaunders/ether/internal/nzb"

// NamedNZB is the NZB of the record for reading its layout anew, with file as the one
// to be played, though the record's layout does not name it.
func (r *Record) NamedNZB(file string) (data []byte, ok bool) {
	if r == nil || r.NZB == nil {
		return nil, false
	}
	hint, all := nzb.MemberHint{Name: file}, []int(nil)
	for i, f := range r.NZB.Files {
		if f != nil && f.Name == file { // posted as it is
			hint.Files = append(hint.Files, i)
		}
		all = append(all, i)
	}
	if len(hint.Files) != 1 {
		hint.Files = all
	}
	return r.NZB.SubsetMeta(func(*nzb.File) bool { return true }, map[string]string{nzb.MetaMember: hint.String()})
}

// MemberNZB is the NZB of the record for playing the file its layout names file, and
// no other: it names the file and what that is posted in (nzb.MemberHint).
// Where the posting has nothing else to play it is the document as it is stored. ok is
// false when the layout does not have the file.
func (r *Record) MemberNZB(file string) (data []byte, ok bool) {
	if r == nil || r.NZB == nil || r.Layout == nil {
		return nil, false
	}
	files := r.NZB.Files
	used := map[*nzb.File]bool{}
	for _, m := range r.Layout.Members {
		if m.Name != file {
			continue
		}
		if len(used) > 0 {
			return nil, false // which one?
		}
		for _, x := range m.Extents {
			if x.File < 0 || x.File >= len(files) || files[x.File] == nil {
				return nil, false
			}
			used[files[x.File]] = true
		}
	}
	if len(used) == 0 {
		return nil, false
	}
	// An archive set stays whole: without its first volume it is a broken one.
	for _, set := range nzb.GroupSets(files) {
		for _, v := range set.Volumes {
			if used[v] {
				for _, w := range set.Volumes {
					used[w] = true
				}
				break
			}
		}
	}
	alone := len(r.Layout.Members) == 1
	for _, f := range files {
		if f != nil && !used[f] && (f.Info.Kind == nzb.KindVideo || f.Info.Kind == nzb.KindISO || f.Info.Kind == nzb.KindUnknown || f.Info.Kind.IsArchive()) {
			alone = false
		}
	}
	if alone {
		return r.XML, len(r.XML) > 0
	}
	hint := nzb.MemberHint{Name: file}
	for i, f := range files {
		if used[f] {
			hint.Files = append(hint.Files, i)
		}
	}
	return r.NZB.SubsetMeta(func(*nzb.File) bool { return true }, map[string]string{nzb.MetaMember: hint.String()})
}
