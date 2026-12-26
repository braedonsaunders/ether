package app

import (
	"context"
	"fmt"

	"github.com/braedonsaunders/ether/internal/state"
)

// replayNotebook takes up the saves that waited when the last run ended, before
// anybody is served: every part that writes one or is told of one is there by now.
func (a *App) replayNotebook(ctx context.Context) {
	if a.state == nil {
		return
	}
	lock := a.instanceLock
	if lock == nil {
		lock = a.opts.lock
	}
	var report state.NotebookReport
	var err error
	if lock != nil {
		err = lock.notebook
	}
	if err == nil {
		report, err = a.state.ReplayNotebook(ctx, a.opts.DataDir, a.notebookTrouble)
	}
	if err != nil {
		a.log.Error("saves that wait for the database are kept in memory only", "component", "state", "err", err)
		a.notebookTrouble(err)
		return
	}
	if report.Waiting > 0 {
		a.log.Info("saves of the last run are stored now", "component", "state", "saves", report.Waiting)
	}
	if report.Aside == "" {
		return
	}
	a.log.Warn("saves that another version of Ether left are not applied", "component", "state", "saves", report.AsideSaves, "path", report.Aside)
	a.observeSystemHealth("waiting_saves_aside", "degraded", asideText(report.AsideSaves, report.Aside))
}

// notebookTrouble says in Problems that saves can't be written down, until they can.
func (a *App) notebookTrouble(err error) {
	if err == nil {
		a.observeSystemHealth("waiting_saves", "ok", "saves that wait for the database are written down")
		return
	}
	a.observeSystemHealth("waiting_saves", "degraded", "Saves that wait for the database are kept in memory only: "+err.Error())
}

func asideText(saves int, path string) string {
	what := "Saves"
	if saves > 0 {
		what = fmt.Sprintf("%d saves (positions, marks or ratings)", saves)
	}
	return what + " were waiting for the database when the server ended, and another version of Ether or another database came after them. They are not applied, so that nothing newer is lost. They are kept in " + path + "; deleting that ends this message."
}
