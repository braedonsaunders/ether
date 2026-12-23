package debrid

import (
	"bytes"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ObservedDisplay is optional, owner-only information from the listing.
// Zero values mean unknown. Selected is nil when the listing does not
// establish the selection. It never contains download links or file ids.
type ObservedDisplay struct {
	Name     string
	Size     int64
	Added    time.Time
	Selected []KeepFile
	addedBy  int // which field gave Added; 0 for none
	// converting: Real-Debrid still reads the magnet, so no files can be
	// chosen yet.
	converting bool
}

// Keep this separate from the comparable identity the matcher consumes.
type displayKey struct{}

type displayFields struct {
	Filename, Name, Bytes, Size, FileSize, Added, UploadDate, Created, CreatedOn, Status json.RawMessage
	CreatedAt                                                                            json.RawMessage `json:"created_at"`
}

func (f displayFields) display() ObservedDisplay {
	var d ObservedDisplay
	d.converting = string(f.Status) == `"magnet_conversion"`
	for _, v := range []json.RawMessage{f.Filename, f.Name} {
		if len(v) > 0 && json.Unmarshal(v, &d.Name) == nil && d.Name != "" {
			break
		}
	}
	if len(d.Name) > 1024 || strings.Contains(d.Name, "://") {
		d.Name = ""
	}
	for _, v := range []json.RawMessage{f.Bytes, f.Size, f.FileSize} {
		if n, err := strconv.ParseInt(strings.Trim(string(v), `"`), 10, 64); err == nil && n > 0 {
			d.Size = n
			break
		}
	}
	for i, v := range []json.RawMessage{f.Added, f.UploadDate, f.Created, f.CreatedOn, f.CreatedAt} {
		if len(v) == 0 {
			continue
		}
		s := strings.Trim(string(v), `"`)
		if n, err := strconv.ParseInt(s, 10, 64); err == nil && n > 0 {
			if n >= 1e12 {
				d.Added = time.UnixMilli(n).UTC()
			} else {
				d.Added = time.Unix(n, 0).UTC()
			}
		} else {
			d.Added, _ = time.Parse(time.RFC3339Nano, s)
		}
		if d.Added.Year() > 9999 {
			d.Added = time.Time{}
		}
		if !d.Added.IsZero() {
			d.addedBy = i + 1
			break
		}
	}
	return d
}

// Decode optional fields independently of the provider's identity and
// state decoder. A malformed display value cannot invalidate a reading.
func displayRows(raw []byte) []displayFields {
	raw = bytes.TrimSpace(raw)
	if bytes.HasPrefix(raw, []byte("{")) {
		var one displayFields
		if json.Unmarshal(raw, &one) == nil {
			return []displayFields{one}
		}
		return nil
	}
	var rows []displayFields
	if json.Unmarshal(raw, &rows) != nil {
		return nil
	}
	return rows
}

func displayAt(rows []displayFields, i int) ObservedDisplay {
	if i < len(rows) {
		return rows[i].display()
	}
	return ObservedDisplay{}
}

func displayFiles[T any](files []T, file func(T) (string, int64)) []KeepFile {
	if len(files) == 0 || len(files) > 4096 {
		return nil
	}
	out := make([]KeepFile, 0, len(files))
	for _, f := range files {
		name, size := file(f)
		path := keepPath(name)
		if path == "" || len(path) > 1024 || strings.Contains(path, "://") || size < 0 {
			return nil
		}
		out = append(out, KeepFile{path, size, true})
	}
	return out
}

// guardDisplay blanks names that repeat the account's credential.
func (o *Observation) guardDisplay(key string) {
	for item, d := range o.Display {
		if providerCredentialEcho(key, d.Name) || slices.ContainsFunc(d.Selected, func(f KeepFile) bool { return providerCredentialEcho(key, f.Path) }) {
			d.Name, d.Selected = "", nil
			o.Display[item] = d
		}
	}
}

// lookupAdded is what a by-id answer says about the add time, read as the
// listing's.
func lookupAdded(p Provider, body []byte) ObservedDisplay {
	raw := json.RawMessage(body)
	switch p.(type) {
	case *torBox:
		var env struct{ Data json.RawMessage }
		_ = json.Unmarshal(body, &env)
		raw = env.Data
	case *allDebrid:
		var env struct{ Data json.RawMessage }
		_ = json.Unmarshal(body, &env)
		return adAdded(env.Data)
	}
	return addedOf(raw)
}

// adAdded is the add time in the data of an AllDebrid status answer.
func adAdded(data []byte) ObservedDisplay {
	var one struct{ Magnets json.RawMessage }
	_ = json.Unmarshal(data, &one)
	return addedOf(one.Magnets)
}

// addedOf is the add time of the one row in raw.
func addedOf(raw []byte) ObservedDisplay {
	rows := displayRows(raw)
	if len(rows) != 1 {
		return ObservedDisplay{}
	}
	d := rows[0].display()
	return ObservedDisplay{Added: d.Added, addedBy: d.addedBy}
}

// sameAdded reports the same add time, from the same field: equal to the
// whole second, since a listing and an item's own answer may write
// different fractions of it.
func (d ObservedDisplay) sameAdded(other ObservedDisplay) bool {
	return d.addedBy == other.addedBy && d.Added.Unix() == other.Added.Unix()
}
