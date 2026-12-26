package responseexpiry

import (
	"runtime"
	"strings"
)

// reporters are the functions through which a part of a page says that it is missing.
var reporters = []string{"ReportHomeWorkPending", "ReportHomeWorkLater", "reportRecommendationPending", "homeRowLeftOut", "homeRowFailed", "homeLacksRow",
	"responseexpiry.Note", "(*Expiry).MarkUnread"}

// Source names the function that has just reported something missing, for the log, and says
// whether nobody waits for it. A report can pass through several observers.
func Source() (name string, later bool) {
	var trace [32]uintptr
	frames := runtime.CallersFrames(trace[:runtime.Callers(2, trace[:])])
	reported := false
	for {
		frame, more := frames.Next()
		reports := false
		for _, reporter := range reporters {
			reports = reports || strings.HasSuffix(frame.Function, reporter)
		}
		switch {
		case reports:
			reported, name = true, ""
			later = later || strings.HasSuffix(frame.Function, "ReportHomeWorkLater")
		case reported && name == "":
			name = frame.Function[strings.LastIndexByte(frame.Function, '/')+1:]
		}
		if !more {
			return name, later
		}
	}
}
