package overlays

import (
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"go.yaml.in/yaml/v3"
)

const designSchemaVersion = 1

type designImport struct {
	Design        StyleOverride `json:"design"`
	RatingSources []string      `json:"ratingSources"`
	Imported      []string      `json:"imported,omitempty"`
	Skipped       []string      `json:"skipped,omitempty"`
	Adjusted      []string      `json:"adjusted,omitempty"`
}

func readEtherDesign(r io.Reader) (designImport, error) {
	var file struct {
		Name          string          `json:"name"`
		SchemaVersion int             `json:"schemaVersion"`
		Design        *StyleOverride  `json:"design"`
		Elements      []CanvasElement `json:"elements"`
		RatingSources []string        `json:"ratingSources"`
	}
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&file); err != nil {
		return designImport{}, err
	}
	if dec.Decode(new(json.RawMessage)) != io.EOF || file.SchemaVersion != designSchemaVersion ||
		strings.TrimSpace(file.Name) == "" || utf8.RuneCountInString(file.Name) > 80 || file.Design == nil ||
		file.Elements == nil || len(file.Elements) > maxCanvasElements || len(file.RatingSources) > 32 {
		return designImport{}, errors.New("invalid poster preset")
	}
	ov := *file.Design
	if ov.Canvas == nil {
		ov.Canvas = &CanvasDesign{}
	}
	ov.Canvas.Elements = file.Elements
	for i, el := range ov.Canvas.Elements {
		p := clampPlacement(el.placement())
		el.X, el.Y, el.Scale, el.Opacity = p.X, p.Y, p.Scale, p.Opacity
		if el.FontSize != 0 {
			el.FontSize = clampValue(el.FontSize, .5, 3)
		}
		if el.Width != 0 {
			minWidth := .04
			if el.Shape == "line" {
				minWidth = .01
			}
			el.Width = clampValue(el.Width, minWidth, 1)
		}
		if el.Height != 0 {
			el.Height = clampValue(el.Height, .01, 1)
		}
		el.StrokeWidth = clampValue(el.StrokeWidth, 0, 16)
		ov.Canvas.Elements[i] = el
	}
	for id, p := range ov.Canvas.Objects {
		ov.Canvas.Objects[id] = clampPlacement(p)
	}
	if frame := ov.StatusFrame; frame != nil {
		frame.Thickness = max(2, min(24, frame.Thickness))
		frame.Radius = max(0, min(48, frame.Radius))
	}
	cfg := ApplyOverride(Settings{RatingSources: file.RatingSources}, ov)
	if err := validateSettings(cfg); err != nil {
		return designImport{}, err
	}
	return designImport{Design: normalizeStyleOverride(ov), RatingSources: file.RatingSources}, nil
}

func clampValue(value, lower, upper float64) float64 { return max(lower, min(upper, value)) }

func clampPlacement(p ObjectPlacement) ObjectPlacement {
	p.Scale = clampValue(p.Scale, 0, 3)
	if p.X != nil {
		*p.X = clampValue(*p.X, -.1, 1.1)
	}
	if p.Y != nil {
		*p.Y = clampValue(*p.Y, -.1, 1.1)
	}
	if p.Opacity != nil {
		*p.Opacity = clampValue(*p.Opacity, 0, 1)
	}
	return p
}

// Parse the YAML document as data. Kometa may reference external assets and
// files. Their names can be mapped, but this importer never opens them.
func readKometaDesign(r io.Reader) (designImport, error) {
	var doc yaml.Node
	dec := yaml.NewDecoder(r)
	if err := dec.Decode(&doc); err != nil {
		return designImport{}, err
	}
	if dec.Decode(new(yaml.Node)) != io.EOF || len(doc.Content) != 1 {
		return designImport{}, errors.New("expected one YAML document")
	}
	root := yamlFields(doc.Content[0])
	if len(root) == 0 {
		return designImport{}, errors.New("expected a YAML map")
	}
	var out designImport
	out.Design.Canvas = &CanvasDesign{Objects: map[string]ObjectPlacement{}}
	used := map[string]bool{}
	add := func(name, kind string, vars map[string]*yaml.Node) {
		if name == "" {
			name = kind
		}
		if len(out.Imported)+len(out.Skipped) >= 100 {
			return
		}
		kind = strings.ReplaceAll(strings.ToLower(kind), "-", "_")
		var layer string
		switch kind {
		case "resolution", "audio_codec", "quality", "video_format", "hdr":
			layer = "marks"
			out.Design.Quality, out.Design.QualityStyle = boolPtr(true), QualityStyleIconRow
		case "ratings", "rating", "imdb", "tmdb", "rt_critic", "rt_audience", "tomatoes", "popcorn", "metacritic":
			layer = "ratings"
			out.Design.Ratings, out.Design.RatingStyle = boolPtr(true), "sources"
			out.Design.RatingLayout, out.Design.RatingSourceFormat = RatingLayoutInfoStrip, RatingSourceIcon
			for _, source := range kometaRatingSources(kind, vars) {
				if !slices.Contains(out.RatingSources, source) {
					out.RatingSources = append(out.RatingSources, source)
				}
			}
		case "network", "streaming", "network_logo":
			layer = "network"
			if kind == "streaming" {
				out.Adjusted = append(out.Adjusted, name)
			}
		case "age", "content_rating", "content_ratings", "certification", "age_rating":
			layer = "age"
			out.Design.AgeRating, out.Design.AgeRatingFormat = boolPtr(true), AgeRatingBadge
		case "release", "coming_soon", "release_status":
			out.Design.StatusFrame = &StatusFrame{Enabled: true, Thickness: 8, Radius: 22, Banner: "top", Shadow: true}
			if yamlText(vars["vertical_align"]) == "bottom" {
				out.Design.StatusFrame.Banner = "bottom"
			}
			if ink := yamlText(vars["back_color"]); validHexColor(ink) {
				out.Design.StatusFrame.Coming, out.Design.StatusFrame.Expected = ink, ink
			}
			layer = "statusFrame"
		case "ribbon", "status":
			layer = "ribbon"
			out.Design.Status, out.Design.RibbonShape = boolPtr(true), RibbonShapeBanner
			out.Design.RibbonTrigger, out.Design.RibbonContent = RibbonTriggerStatus, RibbonContentText
			if yamlText(vars["vertical_align"]) == "bottom" {
				out.Design.RibbonShape = RibbonShapeBottom
			}
			if ink := yamlText(vars["back_color"]); validHexColor(ink) {
				out.Design.RibbonColor, out.Design.RibbonFinish = ink, RibbonFinishFilled
			}
		default:
			out.Skipped = append(out.Skipped, name)
			return
		}
		if used[layer] {
			out.Adjusted = append(out.Adjusted, name)
		} else if layer != "statusFrame" {
			out.Design.Canvas.Objects[layer] = kometaPlacement(vars)
		}
		used[layer] = true
		if kind == "audio_codec" || yamlText(vars["font"]) != "" || yamlText(vars["font_color"]) != "" ||
			yamlText(vars["file"]) != "" || yamlText(vars["url"]) != "" ||
			vars["filters"] != nil || vars["plex_search"] != nil {
			out.Adjusted = append(out.Adjusted, name)
		}
		out.Imported = append(out.Imported, name)
	}

	templates := yamlFields(root["templates"])
	fileLists := []*yaml.Node{root["overlay_files"]}
	libraries := root["libraries"]
	if libraries != nil && libraries.Kind == yaml.MappingNode {
		for i := 1; i < len(libraries.Content); i += 2 {
			fileLists = append(fileLists, yamlFields(libraries.Content[i])["overlay_files"])
		}
	}
	for _, files := range fileLists {
		if files == nil || files.Kind != yaml.SequenceNode {
			continue
		}
		for _, entry := range files.Content {
			fields := yamlFields(entry)
			name := yamlText(fields["default"])
			if name == "" {
				for _, key := range []string{"file", "url", "repo", "git"} {
					if name = yamlText(fields[key]); name != "" {
						break
					}
				}
				if name != "" {
					out.Skipped = append(out.Skipped, name)
				}
				continue
			}
			add(name, name, yamlFields(fields["template_variables"]))
		}
	}
	overlays := root["overlays"]
	if overlays != nil && overlays.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(overlays.Content); i += 2 {
			name := yamlText(overlays.Content[i])
			fields := yamlFields(overlays.Content[i+1])
			kind := name
			vars := map[string]*yaml.Node{}
			template := fields["template"]
			if template != nil && template.Kind == yaml.SequenceNode && len(template.Content) > 0 {
				if len(template.Content) > 1 {
					out.Adjusted = append(out.Adjusted, name)
				}
				template = template.Content[0]
			}
			params := yamlFields(template)
			if ref := yamlText(params["name"]); ref != "" {
				kind = ref
				decl := yamlFields(templates[ref])
				copyYAMLFields(vars, yamlFields(decl["default"]))
				copyYAMLFields(vars, yamlFields(decl["overlay"]))
			}
			copyYAMLFields(vars, params)
			copyYAMLFields(vars, yamlFields(fields["template_variables"]))
			copyYAMLFields(vars, yamlFields(fields["overlay"]))
			copyYAMLFields(vars, fields)
			add(name, kind, vars)
		}
	}
	if len(out.Imported)+len(out.Skipped) == 0 {
		return designImport{}, errors.New("no overlays found")
	}
	out.Adjusted = slices.Compact(out.Adjusted)
	return out, nil
}

func yamlFields(node *yaml.Node) map[string]*yaml.Node {
	fields := map[string]*yaml.Node{}
	if node != nil && node.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(node.Content); i += 2 {
			if key := yamlText(node.Content[i]); key != "" {
				fields[key] = node.Content[i+1]
			}
		}
	}
	return fields
}

func copyYAMLFields(dst, src map[string]*yaml.Node) {
	for k, v := range src {
		dst[k] = v
	}
}

func yamlText(node *yaml.Node) string {
	if node == nil || node.Kind != yaml.ScalarNode || node.Tag == "!!null" {
		return ""
	}
	runes := []rune(strings.TrimSpace(node.Value))
	return string(runes[:min(160, len(runes))])
}

func kometaRatingSources(kind string, vars map[string]*yaml.Node) []string {
	var sources []string
	for _, value := range []string{kind, yamlText(vars["rating"]), yamlText(vars["rating1_image"]), yamlText(vars["rating2_image"]), yamlText(vars["rating3_image"])} {
		if source := kometaRatingSource(strings.ToLower(value)); source != "" && !slices.Contains(sources, source) {
			sources = append(sources, source)
		}
	}
	return sources
}

func kometaRatingSource(kind string) string {
	switch kind {
	case "imdb", "tmdb", "metacritic":
		return kind
	case "rt_critic", "tomatoes", "rt_tomato", "rotten_tomatoes":
		return "tomatoes"
	case "rt_audience", "popcorn", "rt_popcorn":
		return "popcorn"
	}
	return ""
}

func kometaPlacement(vars map[string]*yaml.Node) ObjectPlacement {
	var p ObjectPlacement
	parseAxis := func(offsetKey, alignKey string, span float64) *float64 {
		offset, err := strconv.ParseFloat(yamlText(vars[offsetKey]), 64)
		align := strings.ToLower(yamlText(vars[alignKey]))
		if (err != nil || math.IsNaN(offset) || math.IsInf(offset, 0)) && align == "" {
			return nil
		}
		if math.IsNaN(offset) || math.IsInf(offset, 0) {
			offset = 0
		}
		x := offset / span
		switch align {
		case "center":
			x += .4
		case "right", "bottom":
			x = .8 - x
		}
		return &x
	}
	p.X = parseAxis("horizontal_offset", "horizontal_align", 1000)
	p.Y = parseAxis("vertical_offset", "vertical_align", 1500)
	if size, err := strconv.ParseFloat(yamlText(vars["font_size"]), 64); err == nil && size > 0 {
		p.Scale = size / 48
	}
	return clampPlacement(p)
}

func importStudioDesign(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	body := http.MaxBytesReader(w, r.Body, 256<<10)
	read := readEtherDesign
	if chi.URLParam(r, "format") == "kometa" {
		read = readKometaDesign
	}
	v, err := read(body)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
