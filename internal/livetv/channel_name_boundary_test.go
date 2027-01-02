package livetv

import (
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"go/types"
	"path"
	"strings"
	"testing"
)

// We only need types declared in this package. Never run go list or load
// dependencies (including optional platform SDKs) from a unit test.
type labelImports map[string]*types.Package

func (m labelImports) Import(id string) (*types.Package, error) {
	if m[id] == nil {
		m[id] = types.NewPackage(id, path.Base(id))
		m[id].MarkComplete()
	}
	return m[id], nil
}

func TestChannelNameBoundaries(t *testing.T) {
	pkg, err := build.Default.ImportDir(".", build.ImportComment)
	if err != nil {
		t.Fatal(err)
	}
	fs := token.NewFileSet()
	var files []*ast.File
	for _, filename := range pkg.GoFiles {
		f, err := parser.ParseFile(fs, filename, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	info := &types.Info{Selections: make(map[*ast.SelectorExpr]*types.Selection)}
	// Foreign selectors won't resolve. A local Channel.Name must still resolve.
	cfg := types.Config{Importer: labelImports{}, Error: func(error) {}}
	local, _ := cfg.Check("livetv", fs, files, info)
	allowed := strings.Fields(`
 displayName rawChannel rawSummary presentation withLabel ownerNamed projectLabels reviewLabels
 presentLabels
 defaultAutoBackupName channelRegion MatchGuides channelGuideNames shortlist aiGuideMatches
 planGuideChannels commitGuideReview refreshSnapshotMetadata parseM3U mergeXMLGuide formatXMLTV
 syncMergedDonorInput saveChannelWithMerges sameButForLabels PreviewChannelMerge
 channelSummaries summaryRows channelMatches matchLogos targetFromChannel targetFromSummary
 personalChannel typedBeforeUpdate tuneWithSession TuneDirectStream
 matchLoginLineup validateChannel filterLineup channelFromSummary prepareImportedChannels nameCandidates
 refreshShowcaseChannel ShowcaseLogo sourceName CurrentProgrammeForWatch xtreamChannels
 `)
	permitted := map[string]bool{}
	for _, name := range allowed {
		permitted[name] = true
	}
	found := map[string]int{}
	for _, f := range files {
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(node ast.Node) bool {
				x, ok := node.(*ast.SelectorExpr)
				if !ok || x.Sel.Name != "Name" {
					return true
				}
				sel := info.Selections[x]
				if sel == nil {
					return true
				}
				typ := sel.Recv()
				if ptr, ok := typ.(*types.Pointer); ok {
					typ = ptr.Elem()
				}
				n, ok := typ.(*types.Named)
				if !ok || n.Obj().Pkg() != local {
					return true
				}
				name := n.Obj().Name()
				if name != "Channel" && name != "ChannelSummary" {
					return true
				}
				found[name]++
				if !permitted[fn.Name.Name] {
					t.Errorf("%s %s reads %s.Name", fs.Position(x.Pos()), fn.Name.Name, name)
				}
				return true
			})
		}
	}
	if found["Channel"] == 0 || found["ChannelSummary"] == 0 {
		t.Fatalf("label guard did not resolve channel types: %v", found)
	}
}
