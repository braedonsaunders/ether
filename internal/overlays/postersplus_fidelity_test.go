package overlays

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/ratings"
)

// The fidelity harness draws imported PostersPlus designs on the art, logo and
// facts their own server was given (scripts/postersplus-fidelity) and compares
// the pictures. It writes files for review and never runs in CI:
//
//	ETHER_POSTERPLUS_FIDELITY=<dir> go test ./internal/overlays -run PostersPlusFidelity
//
// <dir> holds designs.json, titles.json, art/ and ref/<id>.png; the run adds
// ours/, diff/ and scores.json.
type fidelityDesign struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Query string `json:"query"`
}

type fidelityTitle struct {
	Key    string `json:"key"`
	Type   string `json:"type"`
	Title  string `json:"title"`
	Year   int    `json:"year"`
	Art    string `json:"art"`
	Cert   string `json:"cert"`
	Label  string `json:"label"`
	Fact   string `json:"fact"` // what the label tells
	Score  int    `json:"score"`
	Logo   *bool  `json:"logo"`
	Genres []struct {
		Name string `json:"name"`
	} `json:"genres"`
}

type fidelityScore struct {
	Design       string  `json:"design"`
	MAE          float64 `json:"meanAbsoluteError"`
	RMSE         float64 `json:"rootMeanSquareError"`
	ChangedShare float64 `json:"changedShare"`
	PSNR         float64 `json:"psnr"`
	SSIM         float64 `json:"ssim"`
	// Rows are the import's own words on what it could not take over.
	Rows []overlayImport `json:"rows,omitempty"`
}

func TestPostersPlusFidelity(t *testing.T) {
	dir := os.Getenv("ETHER_POSTERPLUS_FIDELITY")
	if dir == "" {
		t.Skip("set ETHER_POSTERPLUS_FIDELITY to a review directory")
	}
	s := New(nil, Options{})
	var designs []fidelityDesign
	var titles []fidelityTitle
	readFidelityJSON(t, filepath.Join(dir, "designs.json"), &designs)
	readFidelityJSON(t, filepath.Join(dir, "titles.json"), &titles)
	only := os.Getenv("ETHER_POSTERPLUS_ONLY")
	var scores []fidelityScore
	for _, design := range designs {
		if only != "" && !strings.Contains(design.ID, only) {
			continue
		}
		at := slices.IndexFunc(titles, func(v fidelityTitle) bool { return v.Key == design.Title })
		if at < 0 {
			t.Fatalf("%s: no title %q", design.ID, design.Title)
		}
		ref, err := readPNG(filepath.Join(dir, "ref", design.ID+".png"))
		if err != nil {
			t.Logf("%s: no original (%v)", design.ID, err)
			continue
		}
		imported, err := readPostersPlusDesign(strings.NewReader("share=1&" + design.Query))
		if err != nil {
			t.Fatalf("%s: %v", design.ID, err)
		}
		wide := ref.Bounds().Dx() > ref.Bounds().Dy()
		got, err := renderFidelityEther(s, dir, titles[at], wide, imported)
		if err != nil {
			t.Fatalf("%s: %v", design.ID, err)
		}
		if err := writePNG(filepath.Join(dir, "ours", design.ID+".png"), got); err != nil {
			t.Fatal(err)
		}
		score, diff := comparePosters(ref, got)
		score.Design = design.ID
		for _, row := range imported.Report {
			if row.Status != "ready" {
				score.Rows = append(score.Rows, row)
			}
		}
		if err := writePNG(filepath.Join(dir, "diff", design.ID+".png"), diff); err != nil {
			t.Fatal(err)
		}
		scores = append(scores, score)
		t.Logf("%-34s PSNR=%5.2f SSIM=%.4f MAE=%6.2f changed=%5.1f%% rows=%v", design.ID, score.PSNR, score.SSIM, score.MAE, 100*score.ChangedShare, score.Rows)
	}
	out, _ := json.MarshalIndent(scores, "", "  ")
	if err := os.WriteFile(filepath.Join(dir, "scores.json"), out, 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFidelityJSON(t *testing.T, path string, into any) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(data, into)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// renderFidelityEther draws the design through the plan and title treatment
// that library titles get.
func renderFidelityEther(s *Service, dir string, v fidelityTitle, wide bool, imported postersPlusImport) (*image.RGBA, error) {
	cfg := normalizeSettings(ApplyOverride(Settings{RatingSources: imported.RatingSources}, imported.Design))
	if err := validateSettings(cfg); err != nil {
		return nil, err
	}
	shape := "tall"
	if wide {
		cfg, shape = cfg.forLandscape(), "wide"
	}
	art, err := readPNG(filepath.Join(dir, "art", v.Art+"-"+shape+".png"))
	if err != nil {
		return nil, err
	}
	title := core.Title{Type: core.TypeMovie, Title: v.Title, Year: v.Year, Runtime: 48 * time.Minute, ContentRating: v.Cert}
	if v.Type == "tv" {
		title.Type = core.TypeShow
	}
	for _, g := range v.Genres {
		title.Genres = append(title.Genres, g.Name)
	}
	var logo []byte
	if cfg.ArtworkMode == ArtworkModeTextless && (v.Logo == nil || *v.Logo) {
		if logo, err = os.ReadFile(filepath.Join(dir, "art", v.Art+"-logo.png")); err != nil {
			return nil, err
		}
	}
	var scores []ratings.Badge
	if v.Score > 0 {
		scores = []ratings.Badge{{Source: "imdb", Value: float64(v.Score) / 10, Scale: 10}}
	}
	cfg, typed := studioTitleTreatment(cfg, &title, cfg.ArtworkMode == ArtworkModeTextless, len(logo) > 0)
	plan := posterPlan(&title, cfg, time.Time{}, Facts{}, scores, nil, nil, "en-US")
	plan.Elements.titleFallback = typed
	if v.Label != "" {
		plan.Elements.StatusLabels, plan.Elements.StatusFact = []string{v.Label}, v.Fact
	}
	return art, s.paintStudio(context.Background(), art, plan.Elements, plan.Labels, logo, cfg)
}

func comparePosters(ref, got *image.RGBA) (fidelityScore, *image.RGBA) {
	b := ref.Bounds().Intersect(got.Bounds())
	diff := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	var abs, sq float64
	changed, n := 0, 0
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			r, g := ref.RGBAAt(x, y), got.RGBAAt(x, y)
			d := [3]float64{float64(r.R) - float64(g.R), float64(r.G) - float64(g.G), float64(r.B) - float64(g.B)}
			peak := 0.0
			for _, v := range d {
				abs += math.Abs(v)
				sq += v * v
				peak = max(peak, math.Abs(v))
			}
			if peak > 24 {
				changed++
			}
			n++
			// Grey copy of the reference, with differences in red by strength.
			grey := uint8((int(r.R)*3 + int(r.G)*6 + int(r.B)) / 30)
			heat := uint8(min(255, peak*2))
			diff.SetRGBA(x-b.Min.X, y-b.Min.Y, color.RGBA{R: max(grey, heat), G: grey, B: grey, A: 255})
		}
	}
	samples := float64(n * 3)
	mse := sq / samples
	psnr := math.Inf(1)
	if mse > 0 {
		psnr = 10 * math.Log10(255*255/mse)
	}
	score := fidelityScore{MAE: abs / samples, RMSE: math.Sqrt(mse), ChangedShare: float64(changed) / float64(n), PSNR: math.Min(psnr, 99)}
	score.SSIM = ssim(ref, got, b)
	return score, diff
}

// ssim is the mean structural similarity of the luma planes (Wang et al.
// 2004: 11x11 Gaussian window, sigma 1.5, K1 0.01, K2 0.03).
func ssim(a, b *image.RGBA, r image.Rectangle) float64 {
	w, h := r.Dx(), r.Dy()
	luma := func(img *image.RGBA) []float64 {
		out := make([]float64, w*h)
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				c := img.RGBAAt(r.Min.X+x, r.Min.Y+y)
				out[y*w+x] = .299*float64(c.R) + .587*float64(c.G) + .114*float64(c.B)
			}
		}
		return out
	}
	x, y := luma(a), luma(b)
	const radius = 5
	var kernel [2*radius + 1]float64
	sum := 0.0
	for i := range kernel {
		d := float64(i - radius)
		kernel[i] = math.Exp(-d * d / (2 * 1.5 * 1.5))
		sum += kernel[i]
	}
	for i := range kernel {
		kernel[i] /= sum
	}
	blur := func(src []float64) []float64 {
		tmp, out := make([]float64, len(src)), make([]float64, len(src))
		for yy := 0; yy < h; yy++ {
			for xx := 0; xx < w; xx++ {
				v := 0.0
				for k := -radius; k <= radius; k++ {
					v += kernel[k+radius] * src[yy*w+min(w-1, max(0, xx+k))]
				}
				tmp[yy*w+xx] = v
			}
		}
		for yy := 0; yy < h; yy++ {
			for xx := 0; xx < w; xx++ {
				v := 0.0
				for k := -radius; k <= radius; k++ {
					v += kernel[k+radius] * tmp[min(h-1, max(0, yy+k))*w+xx]
				}
				out[yy*w+xx] = v
			}
		}
		return out
	}
	mul := func(p, q []float64) []float64 {
		out := make([]float64, len(p))
		for i := range p {
			out[i] = p[i] * q[i]
		}
		return out
	}
	mx, my := blur(x), blur(y)
	sxx, syy, sxy := blur(mul(x, x)), blur(mul(y, y)), blur(mul(x, y))
	c1, c2 := math.Pow(.01*255, 2), math.Pow(.03*255, 2)
	total := 0.0
	for i := range x {
		vx, vy, cov := sxx[i]-mx[i]*mx[i], syy[i]-my[i]*my[i], sxy[i]-mx[i]*my[i]
		total += ((2*mx[i]*my[i] + c1) * (2*cov + c2)) / ((mx[i]*mx[i] + my[i]*my[i] + c1) * (vx + vy + c2))
	}
	return total / float64(len(x))
}

func readPNG(path string) (*image.RGBA, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	src, err := png.Decode(f)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	out := image.NewRGBA(src.Bounds())
	draw.Draw(out, out.Bounds(), src, src.Bounds().Min, draw.Src)
	return out, nil
}

func writePNG(path string, img image.Image) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return err
	}
	return os.WriteFile(path, buf.Bytes(), 0o644)
}
