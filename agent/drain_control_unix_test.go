//go:build darwin || linux

package bee

import (
	"testing"
	"time"
)

func TestControlDrainResume(t *testing.T) {
	oldPoll := drainPoll.Load()
	drainPoll.Store(10 * time.Millisecond)
	defer func() { drainPoll.Store(oldPoll) }()

	egress := &egressConfig{}
	client, status, _ := startControl(t, "https://hive.example", egress)
	// The Hive in this test is not real; keep the sync loop out of it.
	status.setDevice(localState{}, bindingUnpaired)
	egress.setDrainStatus(status)
	var cancelled bool
	dc := newDrainController(status, egress, func() { cancelled = true }, time.Minute)
	status.setDrainController(dc)

	release := egress.beginStream("api.anthropic.com")
	var drain drainStatus
	if code := getJSON(t, client, "PUT", "/v1/drain", `{"draining": true}`, &drain); code != 200 {
		t.Fatalf("PUT draining=true status %d", code)
	}
	if !drain.Draining || drain.ActiveStreams != 1 {
		t.Fatalf("drain = %+v", drain)
	}
	var overview controlOverview
	if code := getJSON(t, client, "GET", "/v1/overview", "", &overview); code != 200 || !overview.Draining {
		t.Fatalf("overview draining = %v (status %d)", overview.Draining, code)
	}
	if code := getJSON(t, client, "PUT", "/v1/drain", `{"draining": false}`, &drain); code != 200 || drain.Draining {
		t.Fatalf("PUT draining=false = %+v (status %d)", drain, code)
	}
	release()
	time.Sleep(80 * time.Millisecond)
	if cancelled {
		t.Fatal("resumed Bee was stopped")
	}
	if status.isDraining() {
		t.Fatal("Bee still draining")
	}
}

func TestControlDrainWithoutControllerIsRefused(t *testing.T) {
	client, _, _ := startControl(t, "https://hive.example", nil)
	if code := getJSON(t, client, "PUT", "/v1/drain", `{"draining": true}`, nil); code != 409 {
		t.Fatalf("status %d, want 409", code)
	}
	if code := getJSON(t, client, "PUT", "/v1/drain", `{}`, nil); code != 400 {
		t.Fatalf("status %d, want 400", code)
	}
	var status drainStatus
	if code := getJSON(t, client, "GET", "/v1/drain", "", &status); code != 200 {
		t.Fatalf("GET status %d", code)
	}
}

func TestControlDrainRejectsTrailingData(t *testing.T) {
	client, status, _ := startControl(t, "https://hive.example", nil)
	status.setDevice(localState{}, bindingUnpaired)
	dc := newDrainController(status, nil, func() {}, time.Minute)
	status.setDrainController(dc)

	for _, body := range []string{
		`{"draining": true}{"draining": false}`,
		`{"draining": true} garbage`,
		`{"draining": true}` + string(make([]byte, 2048)),
	} {
		var drain drainStatus
		if code := getJSON(t, client, "PUT", "/v1/drain", body, &drain); code != 400 {
			t.Fatalf("PUT %q returned %d, want 400", body[:min(len(body), 40)], code)
		}
		if dc.Draining() {
			t.Fatalf("PUT %q changed drain state", body[:min(len(body), 40)])
		}
	}
}
