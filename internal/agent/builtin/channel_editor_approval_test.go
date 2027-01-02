package builtin_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/agent"
	"github.com/braedonsaunders/ether/internal/agent/builtin"
	"github.com/braedonsaunders/ether/internal/agent/tools"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/llm"
	"github.com/braedonsaunders/ether/internal/onair"
	"github.com/braedonsaunders/ether/internal/onair/scene"
	"github.com/braedonsaunders/ether/internal/store"
)

type savedChannels struct {
	*channelBuilderEnv
	saved []livetv.Channel
}

func (s *savedChannels) SaveChannel(_ context.Context, channel livetv.Channel) (livetv.Channel, error) {
	s.saved = append(s.saved, channel)
	return channel, nil
}

type lookShelf struct {
	builtin.OnAirService
	looks []onair.Look
}

func (*lookShelf) Draft(_ context.Context, look onair.Look) (onair.Look, error) {
	look.Scenes = nil
	for _, role := range onair.Roles {
		look.Scenes = append(look.Scenes, onair.StyleScene{Role: role, Enabled: true, Document: scene.Document{Layers: []scene.Layer{{}}}})
	}
	return look, nil
}

func (s *lookShelf) SaveLook(_ context.Context, look onair.Look) (onair.Look, error) {
	s.looks = append(s.looks, look)
	return look, nil
}

// A channel call as a model writes it after reading an earlier Describe it
// call in the same conversation: the host's editorChannel comes along.
const copiedEditorCall = `{"editorChannel":{"id":"","number":"101","name":"","kind":"virtual","enabled":true},` +
	`"channel":{"name":"Bond","number":"101","kind":"virtual","items":[{"key":646,"title":"Dr. No"}]},` +
	`"style":{"name":"Night","scenes":[]}}`

// proposeAndDecide runs one turn on turnRoute and approves its card over HTTP
// from approveRoute, as the console does.
func proposeAndDecide(t *testing.T, turnRoute, approveRoute string) (*savedChannels, *lookShelf, map[string]any, string) {
	t.Helper()
	env, deps := newChannelBuilderEnv()
	call := strings.Replace(copiedEditorCall, `"key":646`, fmt.Sprintf(`"key":%d`, core.MovieKey(646)), 1)
	channels, looks := &savedChannels{channelBuilderEnv: env}, &lookShelf{}
	deps.LiveTV, deps.OnAir = channels, looks
	catalogue := tools.NewCatalogue()
	if err := catalogue.Register(builtin.All(deps)...); err != nil {
		t.Fatal(err)
	}
	model := &channelBuilderModel{scripts: [][]llm.Event{
		channelCall("apply", "livetv_channel_apply", call),
		{{Kind: llm.EventTextDelta, Text: "Ready to review."}},
	}}
	agentStore := agent.NewStore(store.OpenTest(t))
	service := agent.New(agent.Options{Model: model, Catalogue: catalogue, Store: agentStore})
	draft := json.RawMessage(`{"editor":true,"channel":{"id":"","number":"101","name":"","kind":"virtual","enabled":true}}`)
	var approvalID string
	threadID, _, err := service.RunTurn(t.Context(), tools.Principal{IsOwner: true, Surface: "console"}, "", "Create a Bond channel", agent.TurnContext{Route: turnRoute, Draft: draft}, func(chunk agent.Chunk) error {
		if output, ok := chunk["output"].(map[string]any); ok {
			approvalID, _ = output["approvalId"].(string)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if approvalID == "" {
		t.Fatal("the turn made no approval card")
	}
	response := httptest.NewRecorder()
	body := `{"decision":"approved","context":{"route":"` + approveRoute + `"}}`
	service.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/approvals/"+approvalID, strings.NewReader(body)))
	var decided map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &decided); err != nil {
		t.Fatalf("approval response %d %s", response.Code, response.Body)
	}
	// The follow-up turn runs on its own; let it finish before the database closes.
	deadline := time.After(10 * time.Second)
	for service.Running(threadID) {
		select {
		case <-deadline:
			t.Fatal("follow-up turn did not finish")
		case <-time.After(10 * time.Millisecond):
		}
	}
	messages, err := agentStore.AllMessages(t.Context(), threadID)
	if err != nil {
		t.Fatal(err)
	}
	var transcript strings.Builder
	for _, message := range messages {
		transcript.Write(message.Parts)
	}
	return channels, looks, decided, transcript.String()
}

// A model may not turn an Ask Ether approval into one that saves nothing.
func TestAskEtherSavesAChannelWithACopiedEditorDraft(t *testing.T) {
	channels, looks, decided, transcript := proposeAndDecide(t, "/livetv", "/livetv")
	if decided["status"] != "approved" || len(channels.saved) != 1 || len(looks.looks) != 1 {
		t.Fatalf("response %v: saved %d channels and %d looks, want one of each", decided, len(channels.saved), len(looks.looks))
	}
	if saved := channels.saved[0]; saved.Look == nil || saved.Look.LookID != looks.looks[0].ID {
		t.Fatalf("saved channel does not use the saved look: %+v", saved.Look)
	}
	// What is not kept cannot be copied again.
	if strings.Contains(transcript, "editorChannel") {
		t.Fatalf("editor draft kept in the conversation: %s", transcript)
	}
}

// A card from the Describe it dialog only fills the open editor. Approved
// anywhere else it must say so, and leave no look behind.
func TestEditorCardApprovedInAskEtherSavesNothing(t *testing.T) {
	channels, looks, decided, _ := proposeAndDecide(t, "/livetv/channel-builder", "/livetv")
	reason, _ := decided["failureReason"].(string)
	if decided["status"] != "failed" || !strings.Contains(reason, "channel editor") {
		t.Fatalf("response %v, want a failure that names the channel editor", decided)
	}
	if len(channels.saved) != 0 || len(looks.looks) != 0 {
		t.Fatalf("saved %d channels and %d looks, want none", len(channels.saved), len(looks.looks))
	}
}

func TestEditorCardApprovedInTheEditorReturnsTheDraft(t *testing.T) {
	channels, _, decided, _ := proposeAndDecide(t, "/livetv/channel-builder", "/livetv/channel-builder")
	result, _ := decided["result"].(map[string]any)
	if decided["status"] != "approved" || result["channel"] == nil || len(channels.saved) != 0 {
		t.Fatalf("response %v saved %d, want the draft back and nothing saved", decided, len(channels.saved))
	}
}
