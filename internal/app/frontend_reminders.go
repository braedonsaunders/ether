package app

import (
	"context"

	"github.com/braedonsaunders/ether/internal/frontend"
)

func (s surfaceLiveTV) LiveReminders(ctx context.Context, v *frontend.Viewer, q frontend.ReminderRequest) (frontend.ReminderResult, error) {
	u, err := s.viewer(ctx, v)
	if err != nil {
		return frontend.ReminderResult{}, err
	}
	return s.app.livetv.Reminders(s.withApp(ctx), u, q)
}
