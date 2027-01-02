package app

import (
	"os"
	"testing"
	"time"
)

// cardlessEnv makes a pair what two servers without a video card are when they
// are set up and left alone: nothing switched on to share conversions. Losing
// either still goes unnoticed. The processes these tests start inherit it.
const cardlessEnv = "ETHER_TEST_CARDLESS"

func cardless(t *testing.T, test func(*testing.T), env ...string) {
	t.Setenv(cardlessEnv, "1")
	for i := 0; i+1 < len(env); i += 2 {
		t.Setenv(env[i], env[i+1])
	}
	test(t)
}

// peerGone, on a pair without a card, waits until the server that is left knows
// it is on its own and has had time to act on that: what it plays still goes on.
func peerGone(t *testing.T, a *App) {
	t.Helper()
	if os.Getenv(cardlessEnv) == "" {
		return
	}
	until(t, "the lost server is gone", func() bool {
		nodes, err := a.cluster.Nodes(t.Context())
		live := 0
		for _, n := range nodes {
			if n.Live {
				live++
			}
		}
		return err == nil && live == 1
	})
	time.Sleep(5 * time.Second) // the private connection is looked at every two
}

// A film converted in software, asked for at the other door and then without
// the server that began it.
func TestCardlessConvertedFilm(t *testing.T) { cardless(t, TestJellyfinDoorLoss) }

func TestCardlessFile(t *testing.T) {
	cardless(t, TestJellyfinDoorLoss, "ETHER_TEST_DOOR_FILE", "1")
}

func TestCardlessFilmCleanStop(t *testing.T) {
	cardless(t, TestJellyfinDoorLoss, "ETHER_TEST_DOOR_DRAIN", "1")
}

func TestCardlessChannel(t *testing.T) { cardless(t, TestLiveProcessTakeover) }

func TestCardlessChannelCleanStop(t *testing.T) { cardless(t, TestLiveProcessStop) }
