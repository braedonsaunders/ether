package plex

import (
	"context"
	"net/http"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/sessions"
)

type planRecorder struct {
	*sessions.Broker
	plans []frontend.PlanRequest
}

func (b *planRecorder) Plan(ctx context.Context, req frontend.PlanRequest) (frontend.PlayPlan, error) {
	b.plans = append(b.plans, req)
	return b.Broker.Plan(ctx, req)
}

// A timeline that finds its source without a session publishes it. Only a Play
// counts as a start, so the plan says that the source was already playing.
func TestTimelineAdoptsItsSourceWithoutAPlay(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	broker := &planRecorder{Broker: f.broker}
	f.srv.usePlaybackBroker(broker)
	path := "/library/metadata/" + fightClub.Key.String()
	if _, err := f.playback.Prepare(context.Background(), &ownerUser, fightClub.Key, core.ClientCaps{ClientID: "client-1", Protocol: "plex"}); err != nil {
		t.Fatal(err)
	}
	rec := f.get(t, "/:/timeline?state=playing&time=60000&duration=8340000&ratingKey="+fightClub.Key.String()+"&key="+path)
	if rec.Code != http.StatusOK {
		t.Fatalf("timeline: %d %s", rec.Code, rec.Body)
	}
	if len(broker.plans) != 1 || !broker.plans[0].Intent.Adopted {
		t.Fatalf("timeline plans = %+v", broker.plans)
	}
	broker.plans = nil
	f.get(t, "/video/:/transcode/universal/decision?path="+path+"&session=play&directPlay=1&directStream=1&protocol=http", "X-Plex-Session-Identifier", "play")
	if len(broker.plans) == 0 || broker.plans[0].Intent.Adopted {
		t.Fatalf("a Play's plans = %+v", broker.plans)
	}
}
