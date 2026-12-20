package perfharness

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"strings"
)

func (request sweepRequest) priority() int {
	// Get the reported regression into the streamed results even on runs
	// that time out before the rest of the inventory can be replayed.
	if request.client.Name == "plex-web" && request.step.Path == "/library/sections/{movieSection}/collections?X-Plex-Container-Size=50" {
		return -1
	}
	return staticSweepRank(request.key)
}

func (request sweepRequest) variantName() string {
	if request.variant {
		return request.client.Name
	}
	return ""
}

func (request sweepRequest) variantID() string {
	if !request.variant || (request.step.Body == "" && request.step.sweepSkip == "" && request.step.sweepVariant == "") {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(request.step.Body+"\n"+request.step.sweepSkip+"\n"+request.step.sweepVariant)))
}

func (request sweepRequest) sampleKey(phase string) SweepKey {
	return SweepKey{MatrixRouteKey: request.key, Phase: phase, Client: request.variantName(), Variant: request.variantID()}
}

func (request sweepRequest) phases() []string {
	// A second destructive command would see a library changed by the
	// first. Measure commands once against the original worker clone.
	if request.variant && request.key.Method != http.MethodGet && request.key.Method != http.MethodHead {
		return []string{"cold"}
	}
	return []string{"cold", "warm"}
}

func (request sweepRequest) registration(result Result) MatrixRouteKey {
	if !request.variant {
		return request.key
	}
	method, pattern, _ := strings.Cut(result.Route, " ")
	return MatrixRouteKey{request.key.Surface, method, pattern}
}

func sweepSkip(skips map[MatrixRouteKey]string, key, registered MatrixRouteKey) string {
	for _, candidate := range []MatrixRouteKey{
		registered, key, {key.Surface, "*", registered.Pattern},
	} {
		if reason := skips[candidate]; reason != "" {
			return reason
		}
	}
	if key.Method == http.MethodHead {
		return skips[MatrixRouteKey{key.Surface, http.MethodGet, registered.Pattern}]
	}
	return ""
}

func (r *Runner) sweepClientRequests(client Client, s *session, skips map[MatrixRouteKey]string) []sweepRequest {
	var requests []sweepRequest
	mount := client.SharedPrefix + client.Prefix
	steps := client.Steps
	if client.SignIn != nil {
		steps = append([]Step{*client.SignIn}, steps...)
	}
	for _, step := range steps {
		// Cold and warm are supplied by the sweep itself.
		if step.ColdHome {
			continue
		}
		if step.Headers != nil {
			step.sweepVariant += step.Name
		}
		method := sweepMethod(step)
		key := MatrixRouteKey{client.Surface, method, mount + step.Path}
		relative, _, _ := expand(step.Path, s.vars)
		path, _, _ := strings.Cut(mount+relative, "?")
		regMethod, pattern, matched := strings.Cut(r.matrixRoute(client.Surface, method, path), " ")
		reason := sweepSkip(skips, key, MatrixRouteKey{client.Surface, regMethod, pattern})
		if reason == "" && matched {
			reason = sweepSkip(skips, MatrixRouteKey{client.Surface, method, pattern}, MatrixRouteKey{client.Surface, regMethod, pattern})
		}
		if reason == "" {
			reason = step.sweepSkip
		}
		step.Discover = nil
		requests = append(requests, sweepRequest{key: key, client: client, step: step, skip: reason, variant: true})
	}
	return requests
}
