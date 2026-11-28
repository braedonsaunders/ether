// Package xmltv writes XMLTV guide documents for adapters that export one.
package xmltv

import (
	"encoding/xml"
	"io"
	"net/http"
	"os"
	"time"
)

// Serve sends the document write produces, whole or not at all: it is staged
// on disk first, so a failure part-way answers 503 instead of a truncated
// document. Guide exports can be large, which is why they are not held in
// memory.
func Serve(w http.ResponseWriter, write func(*Writer) error) {
	f, err := os.CreateTemp("", "ether-xmltv-*")
	if err == nil {
		defer os.Remove(f.Name())
		defer f.Close()
		doc := &Writer{dst: f}
		doc.start()
		if err = write(doc); err == nil {
			err = doc.finish()
		}
		if err == nil {
			_, err = f.Seek(0, io.SeekStart)
		}
	}
	if err != nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	_, _ = io.Copy(w, f)
}

// Writer encodes channels and programmes into one document. It remembers the
// first write error, which Serve reports once at the end.
type Writer struct {
	dst io.Writer
	enc *xml.Encoder
	err error
}

type icon struct {
	Source string `xml:"src,attr"`
}

func (d *Writer) Write(p []byte) (int, error) {
	n, err := d.dst.Write(p)
	if d.err == nil {
		d.err = err
	}
	return n, err
}

func (d *Writer) start() {
	_, _ = io.WriteString(d, xml.Header+"<tv>")
	d.enc = xml.NewEncoder(d)
}

func (d *Writer) finish() error {
	_ = d.enc.Flush()
	_, _ = io.WriteString(d, "</tv>")
	return d.err
}

// Channel adds one channel element.
func (d *Writer) Channel(id, name string) {
	_ = d.enc.Encode(struct {
		XMLName xml.Name `xml:"channel"`
		ID      string   `xml:"id,attr"`
		Name    string   `xml:"display-name"`
	}{ID: id, Name: name})
}

// Programme adds one programme element; an empty iconURL omits the icon.
func (d *Writer) Programme(channel string, start, stop time.Time, title, desc, iconURL string) {
	var ic *icon
	if iconURL != "" {
		ic = &icon{Source: iconURL}
	}
	const layout = "20060102150405 -0700"
	_ = d.enc.Encode(struct {
		XMLName xml.Name `xml:"programme"`
		Channel string   `xml:"channel,attr"`
		Start   string   `xml:"start,attr"`
		Stop    string   `xml:"stop,attr"`
		Title   string   `xml:"title"`
		Desc    string   `xml:"desc"`
		Icon    *icon    `xml:"icon,omitempty"`
	}{Icon: ic, Channel: channel, Start: start.UTC().Format(layout), Stop: stop.UTC().Format(layout), Title: title, Desc: desc})
}
