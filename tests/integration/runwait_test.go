package integration

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ErnandesCavalheiro/sinuelo/internal/api"
	"github.com/ErnandesCavalheiro/sinuelo/internal/domain"
	"github.com/ErnandesCavalheiro/sinuelo/internal/store"
)

func TestRunWaitAnswersWhenTheRunEnds(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	created, _ := e.createRun(e.fakeAgent(2, 100), "")
	path := "/v1/runs/" + created.ID.String()

	// Nobody runs it yet: the request is held for the time asked, no longer.
	var r store.Run
	start := time.Now()
	if code := e.do("GET", path+"?wait_seconds=0.3", nil, nil, &r); code != 200 || r.Status != domain.RunPending {
		t.Fatalf("code %d, status %s", code, r.Status)
	}
	if took := time.Since(start); took < 300*time.Millisecond || took > 5*time.Second {
		t.Fatalf("held for %s, want 0.3 s", took)
	}

	startWorker(t, fastConfig("wait-"+uuid.NewString()[:4], 1))
	if code := e.do("GET", path+"?wait_seconds=20", nil, nil, &r); code != 200 || r.Status != domain.RunCompleted {
		t.Fatalf("code %d, status %s", code, r.Status)
	}
	// Well before the look every second that backs up the notification.
	if late := time.Since(*r.CompletedAt); late > 500*time.Millisecond {
		t.Errorf("answered %s after the run ended", late)
	}

	// Ended already: at once.
	start = time.Now()
	e.do("GET", path+"?wait_seconds=20&until=reply", nil, nil, &r)
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("waited %s for a run that had ended", took)
	}
}

func TestRunWaitRefusesWhatItCannotAnswer(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	created, _ := e.createRun(e.fakeAgent(1, 0), "")
	path := "/v1/runs/" + created.ID.String()
	for _, q := range []string{"wait_seconds=x", "wait_seconds=-1", "wait_seconds=NaN", "wait_seconds=1&until=never"} {
		if code := e.do("GET", path+"?"+q, nil, nil, nil); code != 400 {
			t.Errorf("%s: %d, want 400", q, code)
		}
	}
	// Another tenant learns nothing, and at once.
	start := time.Now()
	if code := newEnv(t).do("GET", path+"?wait_seconds=20", nil, nil, nil); code != 404 {
		t.Errorf("another tenant: %d, want 404", code)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("another tenant was held for %s", took)
	}
	startWorker(t, fastConfig("wait-"+uuid.NewString()[:4], 1))
	e.waitStatus(created.ID, domain.RunCompleted, 10*time.Second)
}

func TestRunWaitUntilReply(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	model := newScripted(t, anthropicText("Which customer?"))
	runID := e.startRun(e.llmAgent(map[string]any{"model": "anthropic:claude-opus-5-5", "conversation": true}))
	startLLMWorker(t, model.URL, "")
	path := "/v1/runs/" + runID.String()
	var r store.Run
	if code := e.do("GET", path+"?wait_seconds=20&until=reply", nil, nil, &r); code != 200 || r.Status != domain.RunWaiting {
		t.Fatalf("code %d, status %s", code, r.Status)
	}
	// A reply is not the end.
	e.do("GET", path+"?wait_seconds=0.2", nil, nil, &r)
	if r.Status != domain.RunWaiting {
		t.Fatalf("status %s", r.Status)
	}
	e.do("POST", path+"/end", nil, nil, nil)
	if e.do("GET", path+"?wait_seconds=20", nil, nil, &r); r.Status != domain.RunCompleted {
		t.Fatalf("status %s", r.Status)
	}
}

func TestRunWaitDoesNotHoldUpShutdown(t *testing.T) {
	drainQueue(t)
	e := newEnv(t)
	e.noWorker = true
	created, _ := e.createRun(e.fakeAgent(1, 0), "")
	stopping := make(chan struct{})
	srv := httptest.NewServer((&api.Server{Store: st, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Stopping: stopping}).Handler())
	defer srv.Close()
	time.AfterFunc(200*time.Millisecond, func() { close(stopping) })
	req, _ := http.NewRequest("GET", srv.URL+"/v1/runs/"+created.ID.String()+"?wait_seconds=30", nil)
	req.Header.Set("Authorization", "Bearer "+e.key)
	start := time.Now()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if took := time.Since(start); resp.StatusCode != 200 || took > 10*time.Second {
		t.Fatalf("status %d after %s", resp.StatusCode, took)
	}
	e.do("POST", "/v1/runs/"+created.ID.String()+"/cancel", nil, nil, nil)
}
