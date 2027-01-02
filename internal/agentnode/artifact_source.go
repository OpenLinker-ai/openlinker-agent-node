package agentnode

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/hostpolicy"
	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/wirejson"
)

var errArtifactReport = errors.New("incomplete or ambiguous provider report")

type artifactSource string

func configureArtifactSource(get EnvLookup, adapter Adapter, helper *LocalHelperServer) (Adapter, error) {
	value := get(hostpolicy.ArtifactSourceEnv)
	switch value {
	case "":
		return adapter, nil
	case "final_only", "stream_only", "both":
	default:
		return nil, errors.New("artifact text source must be final_only, stream_only or both")
	}
	source := artifactSource(value)
	switch a := adapter.(type) {
	case HTTPAdapter:
		u, err := url.Parse(a.URL)
		if err != nil || u.Hostname() == "" || u.Scheme != "http" && u.Scheme != "https" {
			return nil, errors.New("artifact text source requires an HTTP adapter endpoint")
		}
		a.artifacts = source
		adapter = a
	case CommandAdapter:
		if strings.TrimSpace(a.Command) == "" {
			return nil, errors.New("artifact text source requires a configured command")
		}
		a.artifacts = source
		adapter = a
	default:
		return nil, errors.New("artifact text source is unavailable for this adapter")
	}
	if helper != nil {
		helper.strictArtifacts = true
	}
	return adapter, nil
}

func (s artifactSource) features(policy invitedCallerPolicy) []string {
	features := policy.RuntimeFeatures()
	if s != "" {
		features = append(features, "artifact_text."+string(s)+".v1")
	}
	return features
}

func (a HTTPAdapter) RuntimeFeatures() []string {
	return a.artifacts.features(a.invitedCallerPolicy)
}

func (a CommandAdapter) RuntimeFeatures() []string {
	return a.artifacts.features(a.invitedCallerPolicy)
}

func readArtifactResponse(response *http.Response) (any, error) {
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxAdapterOutputBytes+1))
	if err != nil || len(raw) > maxAdapterOutputBytes {
		return nil, errArtifactReport
	}
	return decodeArtifactReport(raw)
}

func decodeArtifactReport(raw []byte) (any, error) {
	fields, ok := wirejson.Fields(raw)
	if !ok {
		return nil, errArtifactReport
	}
	var report map[string]any
	if json.Unmarshal(raw, &report) != nil {
		return nil, errArtifactReport
	}
	result := adapterResultFromMap(report)
	if fields["status"] != nil && report["status"] != "success" || report["error"] != nil {
		return nil, errArtifactReport
	}
	output := report
	if nested, exists := fields["output"]; exists {
		if m, ok := report["output"].(map[string]any); ok {
			output = m
			var unique bool
			fields, unique = wirejson.Fields(nested)
			if !unique {
				return nil, errArtifactReport
			}
		} else {
			output = nil
		}
	}
	if artifacts, ok := output["artifacts"].([]any); ok {
		var items []json.RawMessage
		if json.Unmarshal(fields["artifacts"], &items) != nil || len(items) != len(artifacts) {
			return nil, errArtifactReport
		}
		for i, item := range artifacts {
			restrictArtifact(item, wirejson.Valid(items[i]))
		}
	}
	if values, ok := report["events"].([]any); ok {
		envelope, _ := wirejson.Fields(raw)
		var items []json.RawMessage
		if json.Unmarshal(envelope["events"], &items) != nil || len(items) != len(values) {
			return nil, errArtifactReport
		}
		for i, item := range values {
			event, _ := item.(map[string]any)
			if event["event_type"] == "run.artifact.delta" {
				restrictArtifact(event["payload"], wirejson.Valid(items[i]))
			}
		}
	}
	return result, nil
}

func restrictArtifact(value any, unambiguous bool) {
	artifact, ok := value.(map[string]any)
	if !ok || artifact["visibility"] != "shared" {
		return
	}
	id, _ := artifact["artifact_id"].(string)
	if !unambiguous || id == "" || id == "default" || id != strings.TrimSpace(id) || utf8.RuneCountInString(id) > 200 || artifact["artifact_type"] != "text" {
		artifact["visibility"] = "private"
	}
}

func strictHelperEvent(raw []byte) bool {
	if !wirejson.Valid(raw) {
		return false
	}
	fields, ok := wirejson.Fields(raw)
	if !ok || fields["event_type"] == nil || bytes.Equal(fields["event_type"], []byte("null")) {
		return false
	}
	for key := range fields {
		if key != "event_type" && key != "run_id" && key != "payload" {
			return false
		}
	}
	return true
}
