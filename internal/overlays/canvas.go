package overlays

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"image/png"
	"math"
	"sort"
	"unicode/utf8"

	xdraw "golang.org/x/image/draw"
)

// ObjectPlacement uses the poster's width and height as the coordinate space.
// A nil X or Y leaves that axis under the automatic layout.
type ObjectPlacement struct {
	X      *float64 `json:"x,omitempty"`
	Y      *float64 `json:"y,omitempty"`
	Scale  float64  `json:"scale,omitempty"`
	Hidden bool     `json:"hidden,omitempty"`
	Locked bool     `json:"locked,omitempty"`
}

type CanvasDesign struct {
	Objects map[string]ObjectPlacement `json:"objects,omitempty"`
	Order   []string                   `json:"order,omitempty"`
	Text    string                     `json:"text,omitempty"`
	Shape   string                     `json:"shape,omitempty"`
}

func canvasObjectID(id string) bool {
	switch id {
	case "vignette", "logo", "ribbon", "marks", "ratings", "age", "text", "shape":
		return true
	default:
		return false
	}
}

func validateCanvas(d *CanvasDesign) error {
	if d == nil {
		return nil
	}
	if len(d.Objects) > 8 || len(d.Order) > 8 || utf8.RuneCountInString(d.Text) > 80 {
		return errors.New("invalid poster design")
	}
	switch d.Shape {
	case "", "rectangle", "ellipse":
	default:
		return errors.New("unknown poster shape")
	}
	seen := make(map[string]bool)
	for _, id := range d.Order {
		if !canvasObjectID(id) || seen[id] {
			return errors.New("invalid poster layer order")
		}
		seen[id] = true
	}
	for id, p := range d.Objects {
		if !canvasObjectID(id) || p.Scale < 0 || p.Scale > 3 {
			return errors.New("invalid poster object")
		}
		for _, coordinate := range []*float64{p.X, p.Y} {
			if coordinate != nil && (*coordinate < 0 || *coordinate > 1) {
				return errors.New("invalid poster object position")
			}
		}
	}
	return nil
}

func (v Settings) hasDesign() bool {
	visible := func(id string) bool { return !v.Canvas.Objects[id].Hidden }
	return v.Localize || v.Personalize || v.Landscape ||
		(visible("logo") && v.ArtworkMode == ArtworkModeTextless) ||
		(visible("vignette") && (v.Vignette == VignetteDark || v.Vignette == VignetteTinted)) ||
		(visible("ribbon") && v.Status && v.RibbonShape != RibbonShapeOff) ||
		(visible("marks") && v.Quality && v.QualityStyle != QualityStyleOff) ||
		(visible("ratings") && (v.Ratings || v.Details) && v.RatingLayout != RatingLayoutOff) ||
		(visible("age") && v.ShowAgeRating() && v.Canvas.Objects["age"].Scale > 0) ||
		(visible("text") && sanitizeLabel(v.Canvas.Text) != "") ||
		(visible("shape") && v.Canvas.Shape != "")
}

type canvasPreviewKey struct{}

type CanvasLayer struct {
	ID     string  `json:"id"`
	Src    string  `json:"src"`
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
	Width  float64 `json:"width"`
	Height float64 `json:"height"`
}

type canvasPreview struct {
	Base   string        `json:"base"`
	Width  int           `json:"width"`
	Height int           `json:"height"`
	Layers []CanvasLayer `json:"layers"`
}

func canvasDataURL(mime string, data []byte) string {
	return "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data)
}

type studioLayer struct {
	id    string
	paint func(*image.RGBA) error
}

// The studio preview receives the same background and measured overlay pixels
// as the server compositor. Keep manipulation coordinates independent of JPEG
// sizing and measure the actual painted extent, including shadows.
func paintStudioLayers(ctx context.Context, dst *image.RGBA, design *CanvasDesign, layers []studioLayer) error {
	preview, _ := ctx.Value(canvasPreviewKey{}).(*canvasPreview)
	if preview == nil && design == nil {
		for _, layer := range layers {
			if err := layer.paint(dst); err != nil {
				return err
			}
		}
		return nil
	}
	w, h := dst.Bounds().Dx(), dst.Bounds().Dy()
	if preview != nil {
		var base bytes.Buffer
		if err := jpeg.Encode(&base, dst, &jpeg.Options{Quality: 88}); err != nil {
			return err
		}
		preview.Base = canvasDataURL("image/jpeg", base.Bytes())
		preview.Width, preview.Height = w, h
		preview.Layers = []CanvasLayer{}
	}
	if design != nil {
		order := make(map[string]int, len(design.Order))
		for i, id := range design.Order {
			order[id] = i + 1
		}
		sort.SliceStable(layers, func(i, j int) bool { return order[layers[i].id] < order[layers[j].id] })
	}
	var scratch *image.RGBA
	for _, layer := range layers {
		if err := ctx.Err(); err != nil {
			return err
		}
		var p ObjectPlacement
		if design != nil {
			p = design.Objects[layer.id]
		}
		if preview == nil && p.Hidden {
			continue
		}
		if preview == nil && p.X == nil && p.Y == nil && (p.Scale == 0 || p.Scale == 1) {
			if err := layer.paint(dst); err != nil {
				return err
			}
			continue
		}
		if scratch == nil {
			scratch = image.NewRGBA(dst.Bounds())
		} else {
			clear(scratch.Pix)
		}
		if err := layer.paint(scratch); err != nil {
			return err
		}
		bounds := alphaBounds(scratch)
		if bounds.Empty() {
			continue
		}
		crop := scratch.SubImage(bounds)
		if preview != nil {
			var data bytes.Buffer
			if err := png.Encode(&data, crop); err != nil {
				return err
			}
			preview.Layers = append(preview.Layers, CanvasLayer{
				ID: layer.id, Src: canvasDataURL("image/png", data.Bytes()),
				X: float64(bounds.Min.X) / float64(w), Y: float64(bounds.Min.Y) / float64(h),
				Width: float64(bounds.Dx()) / float64(w), Height: float64(bounds.Dy()) / float64(h),
			})
			continue
		}
		scale := p.Scale
		if scale <= 0 {
			scale = 1
		}
		scale = min(scale, float64(w)/float64(bounds.Dx()), float64(h)/float64(bounds.Dy()))
		tw := max(1, int(math.Round(float64(bounds.Dx())*scale)))
		th := max(1, int(math.Round(float64(bounds.Dy())*scale)))
		x, y := bounds.Min.X, bounds.Min.Y
		if p.X != nil {
			x = int(math.Round(*p.X * float64(w)))
		}
		if p.Y != nil {
			y = int(math.Round(*p.Y * float64(h)))
		}
		x, y = min(max(0, x), w-tw), min(max(0, y), h-th)
		xdraw.CatmullRom.Scale(dst, image.Rect(x, y, x+tw, y+th), crop, bounds, draw.Over, nil)
	}
	return nil
}

func alphaBounds(img *image.RGBA) image.Rectangle {
	var bounds image.Rectangle
	for y := 0; y < img.Rect.Dy(); y++ {
		row := img.Pix[y*img.Stride:]
		for x := 0; x < img.Rect.Dx(); x++ {
			if row[x*4+3] != 0 {
				bounds = bounds.Union(image.Rect(x, y, x+1, y+1))
			}
		}
	}
	return bounds
}

func (s *Service) paintPosterText(dst *image.RGBA, text string, accent color.NRGBA, scale float64) error {
	face, err := s.renderFace(math.Max(12, 25*scale))
	if err != nil {
		return err
	}
	defer face.Close()
	w, h := dst.Bounds().Dx(), dst.Bounds().Dy()
	drawCenteredTextWithShadow(dst, face, fitStudioLabel(face, sanitizeLabel(text), w*9/10),
		image.Rect(0, h*2/5, w, h*2/5+max(22, int(40*scale))), accent)
	return nil
}
