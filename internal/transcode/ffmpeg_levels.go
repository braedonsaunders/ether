package transcode

import (
	"regexp"
	"slices"
	"strings"
)

// Drivers and libraries write to ffmpeg's stderr, some of them at every start. Only the
// level that ffmpeg puts on its own lines tells the two apart.
var (
	ffmpegError = regexp.MustCompile(`\[(error|fatal|panic)\] `)
	ffmpegLevel = regexp.MustCompile(`^((?:\[[^\[\]]+ @ [0-9a-fA-Fx]+\] )*)\[(?:panic|fatal|error|warning)\] `)
)

// withLevels asks ffmpeg to mark its lines. The plus keeps its other habits: without it a
// line that comes a thousand times is written a thousand times. It reports whether the
// lines will be marked.
func withLevels(args []string) ([]string, bool) {
	i := slices.Index(args, "-loglevel")
	if i < 0 || i+1 == len(args) || args[i+1] != "warning" {
		return args, false
	}
	args = slices.Clone(args)
	args[i+1] = "+level+warning"
	return args, true
}

// withoutLevel gives a line back as ffmpeg writes it without marks. Everything that reads
// a converter's words, and what goes into logs and reports, knows them that way.
func withoutLevel(line string) string { return ffmpegLevel.ReplaceAllString(line, "$1") }

// heard keeps a line of the converter and gives it back as it is kept.
func (r *run) heard(line string) string {
	if ffmpegError.MatchString(line) {
		r.gaveReason.Store(true)
	}
	line = withoutLevel(line)
	r.stderr.add(line)
	return line
}

// ffmpegFirst puts ffmpeg's own errors before what a driver printed around them, because
// only the beginning is shown.
func ffmpegFirst(stderr string) string {
	lines := strings.Split(strings.TrimSpace(stderr), "\n")
	slices.SortStableFunc(lines, func(a, b string) int {
		switch own := ffmpegError.MatchString(a); {
		case own == ffmpegError.MatchString(b):
			return 0
		case own:
			return -1
		}
		return 1
	})
	return strings.Join(lines, "\n")
}
