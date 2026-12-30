package beewire

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
)

// ControlWorkspaces declares, in the X-Bee-Controls header, that a Bee hosts
// workspaces: long-lived sandboxes whose terminal Hive drives over one tunnel
// stream. A Bee that does not declare it is never sent one, and an older Bee
// that receives one rejects it as a host outside its allowlist, so the
// declaration is what keeps the two sides apart.
const ControlWorkspaces = "workspaces"

// WorkspaceLimitsHeader announces, on a Bee's connection request, the
// workspace capacity Hive may schedule against. Without it Hive assumes one
// sandbox per Bee, which is the Manager's own default and the safe minimum.
const WorkspaceLimitsHeader = "X-Bee-Workspace"

// WorkspaceLimits is the JSON value of WorkspaceLimitsHeader.
type WorkspaceLimits struct {
	MaxSessions int `json:"max_sessions"`
	// Harnesses names the official agent harnesses this Bee can run in a
	// sandbox. Empty means the Bee hosts a plain terminal only.
	Harnesses []string `json:"harnesses,omitempty"`
	// Inference says a harness's model traffic can be carried to Hive over
	// this Bee's tunnel instead of requiring sandbox network access.
	Inference bool `json:"inference,omitempty"`
}

// The official agent harnesses a Bee can host. The harness runs unmodified
// inside the sandbox; only its model endpoint points at the workspace bridge.
const (
	HarnessCodex  = "codex"
	HarnessClaude = "claude"
)

// WorkspaceInference is the open metadata of a Bee-initiated stream carrying
// one sandbox's HTTP model requests to Hive: {"workspace_inference":{...}}.
// The tunnel is already authenticated, and Hive checks the workspace belongs
// to this Provider before serving it, so the sandbox never holds a buyer key.
type WorkspaceInference struct {
	ID string `json:"id"`
}

// WorkspaceInferenceMetadata is the open metadata a Bee sends when it opens a
// stream for one sandbox's model traffic. Hive routes the stream by the id and
// verifies the workspace belongs to the connecting Provider.
func WorkspaceInferenceMetadata(id string) []byte {
	open := struct {
		WorkspaceInference WorkspaceInference `json:"workspace_inference"`
	}{WorkspaceInference: WorkspaceInference{ID: id}}
	raw, _ := json.Marshal(open)
	return raw
}

// WorkspaceEvent is the open metadata of a Bee-initiated notification stream:
// {"workspace_event":{...}}. It is how an exit reaches Hive while no buyer
// stream is attached. The tunnel is already authenticated, and Hive checks the
// workspace belongs to this Provider before acting on it.
type WorkspaceEvent struct {
	ID    string `json:"id"`
	State string `json:"state"`
	Code  int    `json:"code,omitempty"`
}

// WorkspaceLost says the Bee destroyed the sandbox because it could not reach
// Hive for the whole disconnect grace period. Hive treats it as a lost
// Provider, not as the buyer ending the session, so the block in progress is
// refunded before it is ever settled to the Provider.
const WorkspaceLost = "lost"

// WorkspaceBusyCode is the problem code a Bee reports when another terminal is
// already attached. Hive refuses the new attach without ending the session the
// first terminal is using.
const WorkspaceBusyCode = "BEE-WORKSPACE-BUSY"

// A workspace stream's action. Attach starts the sandbox if it is not running
// and streams its terminal; stop takes the whole sandbox down; status reports
// what the Bee still holds, without starting anything.
const (
	WorkspaceAttach = "attach"
	WorkspaceStop   = "stop"
	WorkspaceStatus = "status"
)

// WorkspaceSpec is the open metadata of a workspace stream. It is the whole
// authority the Bee gets: which image, how much of the machine, how long. A
// stream that carries one has already been authorized by Hive, which is why it
// does not go through the egress target allowlist. CPU, MemoryMB and TTL are
// requests: the Bee clamps each to its own configured ceiling.
type WorkspaceSpec struct {
	ID       string   `json:"id"`
	Action   string   `json:"action,omitempty"`
	Image    string   `json:"image,omitempty"`
	Command  []string `json:"command,omitempty"`
	CPU      float64  `json:"cpu,omitempty"`
	MemoryMB int      `json:"memory_mb,omitempty"`
	TTL      int      `json:"ttl_s,omitempty"`
	// Harness selects an official agent harness to run instead of a plain
	// terminal. It must be one this Bee advertised; the Bee rejects one it did
	// not offer rather than silently running something else.
	Harness string `json:"harness,omitempty"`
	// Model is the model the harness asks Hub for. The sandbox has no network;
	// the workspace bridge carries these requests to Hive over the tunnel.
	Model string `json:"model,omitempty"`
	// Effort is the reasoning effort the harness asks for, empty for the
	// harness's default.
	Effort string `json:"effort,omitempty"`
}

// Workspace frame kinds. Data carries terminal bytes in either direction; the
// others are JSON and travel Bee to Hive only. Status answers a status stream:
// it says whether the sandbox is still live, so Hive can decide about the next
// block without charging for a machine that is gone. InputEOF carries no
// payload: it closes the sandbox's stdin, which is how a non-interactive
// harness learns its prompt is complete.
const (
	FrameData     byte = 1
	FrameExit     byte = 2
	FrameError    byte = 3
	FrameReady    byte = 4
	FrameStatus   byte = 5
	FrameInputEOF byte = 6
)

// MaxWorkspaceFrame bounds one frame. The tunnel carries frames of up to 1 MiB
// and a terminal write larger than this is split rather than rejected.
const MaxWorkspaceFrame = 32 << 10

// ErrWorkspaceFrame reports a frame whose length is past MaxWorkspaceFrame or
// whose kind is unknown. The stream is unusable after it.
var ErrWorkspaceFrame = errors.New("beewire: malformed workspace frame")

// WorkspaceExit is the frame a sandbox's terminal ends with.
type WorkspaceExit struct {
	Code int `json:"code"`
}

// WorkspaceError is the frame a sandbox that could not start ends with.
type WorkspaceError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// WorkspaceReady is the frame a sandbox sends once its terminal is live. It is
// a health signal, not a billing one: Hive starts a workspace's clock on the
// buyer's first successful data frame, not on this.
type WorkspaceReady struct {
	ID string `json:"id"`
}

// Workspace status values. "unknown" means the Bee holds no record: the
// sandbox either never existed here or was lost with a Bee restart.
const (
	WorkspaceRunning = "running"
	WorkspaceExited  = "exited"
	WorkspaceUnknown = "unknown"
)

// WorkspaceStatusReport answers a status stream.
type WorkspaceStatusReport struct {
	ID    string `json:"id"`
	State string `json:"state"`
	Code  int    `json:"code,omitempty"`
}

// WriteWorkspaceFrame writes one framed message. The payload is copied into a
// single Write so a concurrent writer cannot interleave its header.
func WriteWorkspaceFrame(w io.Writer, kind byte, payload []byte) error {
	if len(payload) > MaxWorkspaceFrame {
		return ErrWorkspaceFrame
	}
	frame := make([]byte, 5+len(payload))
	frame[0] = kind
	binary.BigEndian.PutUint32(frame[1:5], uint32(len(payload)))
	copy(frame[5:], payload)
	_, err := w.Write(frame)
	return err
}

// ReadWorkspaceFrame reads one framed message. The returned payload is a fresh
// slice the caller owns.
func ReadWorkspaceFrame(r io.Reader) (byte, []byte, error) {
	var header [5]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return 0, nil, err
	}
	kind := header[0]
	length := binary.BigEndian.Uint32(header[1:5])
	if length > MaxWorkspaceFrame {
		return 0, nil, ErrWorkspaceFrame
	}
	switch kind {
	case FrameData, FrameExit, FrameError, FrameReady, FrameStatus, FrameInputEOF:
	default:
		return 0, nil, ErrWorkspaceFrame
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(r, payload); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return 0, nil, err
	}
	return kind, payload, nil
}
