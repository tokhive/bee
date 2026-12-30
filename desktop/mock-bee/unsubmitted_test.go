package main

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

// The unsubmitted scenario answers a pause and a replaced key as a real Bee
// does: neither keeps what stopped the credential before it.
func TestUnsubmittedScenarioFollowsThePersonsChanges(t *testing.T) {
	m := &mock{subs: map[chan string]struct{}{}}
	if err := m.set("unsubmitted"); err != nil {
		t.Fatal(err)
	}
	handler := m.handler()
	send := func(method, path, body string, answer any) {
		t.Helper()
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
		if w.Code != 200 {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
		}
		if answer != nil {
			if err := json.Unmarshal(w.Body.Bytes(), answer); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, name := range []string{"openai", "claude"} {
		for _, step := range []struct{ paused, status string }{{"true", "paused"}, {"false", "unsubmitted"}} {
			send("PUT", "/v1/platforms/"+name+"/supply", `{"paused": `+step.paused+`}`, nil)
			p, _ := m.platform(name)
			if p.Status.ID != step.status || (p.SubmissionProblem != nil) != (step.status == "unsubmitted") {
				t.Errorf("%s with paused=%s: %s, %+v", name, step.paused, p.Status.ID, p.SubmissionProblem)
			}
		}
	}
	id := m.w.apiKeys[0].ID
	var key apiKey
	send("PATCH", "/v1/api-keys/"+id, `{"name": "work"}`, &key)
	if key.SubmissionProblem == nil {
		t.Error("renaming a key cleared why it was not submitted")
	}
	key = apiKey{}
	send("PATCH", "/v1/api-keys/"+id, `{"key": "synthetic-kimi-replacement"}`, &key)
	if key.SubmissionProblem != nil || key.Supply == nil || !key.Supply.Ready {
		t.Errorf("a replaced key kept the old one's problem: %+v", key)
	}
}
