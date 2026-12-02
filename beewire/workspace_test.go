package beewire

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"
)

func TestWorkspaceFramesRoundTrip(t *testing.T) {
	var wire bytes.Buffer
	want := []byte("hello, sandbox")
	if err := WriteWorkspaceFrame(&wire, FrameData, want); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := WriteWorkspaceFrame(&wire, FrameExit, []byte(`{"code":0}`)); err != nil {
		t.Fatalf("write exit: %v", err)
	}
	if err := WriteWorkspaceFrame(&wire, FrameInputEOF, nil); err != nil {
		t.Fatalf("write input eof: %v", err)
	}

	kind, payload, err := ReadWorkspaceFrame(&wire)
	if err != nil || kind != FrameData || !bytes.Equal(payload, want) {
		t.Fatalf("first frame = %d %q %v", kind, payload, err)
	}
	kind, payload, err = ReadWorkspaceFrame(&wire)
	if err != nil || kind != FrameExit || string(payload) != `{"code":0}` {
		t.Fatalf("second frame = %d %q %v", kind, payload, err)
	}
	kind, payload, err = ReadWorkspaceFrame(&wire)
	if err != nil || kind != FrameInputEOF || len(payload) != 0 {
		t.Fatalf("third frame = %d %q %v", kind, payload, err)
	}
	if _, _, err := ReadWorkspaceFrame(&wire); err == nil {
		t.Fatal("expected the stream to end after three frames")
	}
}

func TestWorkspaceFrameRejectsOversize(t *testing.T) {
	var wire bytes.Buffer
	if err := WriteWorkspaceFrame(&wire, FrameData, make([]byte, MaxWorkspaceFrame+1)); !errors.Is(err, ErrWorkspaceFrame) {
		t.Fatalf("write oversize = %v, want ErrWorkspaceFrame", err)
	}
}

func TestWorkspaceFrameRejectsUnknownKind(t *testing.T) {
	wire := bytes.NewReader([]byte{9, 0, 0, 0, 0})
	if _, _, err := ReadWorkspaceFrame(wire); !errors.Is(err, ErrWorkspaceFrame) {
		t.Fatalf("read unknown kind = %v, want ErrWorkspaceFrame", err)
	}
}

// A harness workspace names the harness and model Hive scheduled, and the
// limits a Bee announces say which harnesses it can actually run.
func TestWorkspaceHarnessFieldsRoundTrip(t *testing.T) {
	spec := WorkspaceSpec{ID: "ws_1", Harness: HarnessCodex, Model: "gpt-5.1-codex", Effort: "high"}
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	var decoded WorkspaceSpec
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Harness != HarnessCodex || decoded.Model != spec.Model || decoded.Effort != "high" {
		t.Fatalf("harness fields = %+v", decoded)
	}
	limits := WorkspaceLimits{MaxSessions: 2, Harnesses: []string{HarnessCodex, HarnessClaude}, Inference: true}
	raw, err = json.Marshal(limits)
	if err != nil {
		t.Fatal(err)
	}
	var decodedLimits WorkspaceLimits
	if err := json.Unmarshal(raw, &decodedLimits); err != nil {
		t.Fatal(err)
	}
	if decodedLimits.MaxSessions != 2 || len(decodedLimits.Harnesses) != 2 || !decodedLimits.Inference {
		t.Fatalf("limits = %+v", decodedLimits)
	}
}

// Hive routes a model stream by the workspace id in its metadata; the
// envelope is the one forward-compatible shape Hive already uses for events.
func TestWorkspaceInferenceMetadata(t *testing.T) {
	var open struct {
		WorkspaceInference *WorkspaceInference `json:"workspace_inference"`
	}
	if err := json.Unmarshal(WorkspaceInferenceMetadata("ws_1"), &open); err != nil {
		t.Fatal(err)
	}
	if open.WorkspaceInference == nil || open.WorkspaceInference.ID != "ws_1" {
		t.Fatalf("metadata = %+v", open.WorkspaceInference)
	}
}
