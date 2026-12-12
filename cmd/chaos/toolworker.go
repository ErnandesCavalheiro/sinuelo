package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"time"
)

// toolWorker is a minimal external tool worker speaking the task protocol,
// run as its own process so the harness can kill it mid-call.
func toolWorker(api, key, effectsURL, id string) {
	c := &http.Client{Timeout: 40 * time.Second}
	post := func(path string, body any) (*http.Response, []byte, error) {
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest("POST", api+path, bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		res, err := c.Do(req)
		if err != nil {
			return nil, nil, err
		}
		defer res.Body.Close()
		raw, _ := io.ReadAll(res.Body)
		return res, raw, nil
	}
	log.SetOutput(os.Stdout)
	sem := make(chan struct{}, 8)
	for {
		sem <- struct{}{}
		res, raw, err := post("/v1/tasks/poll", map[string]any{"worker_id": id, "serves": map[string][]string{"chaos": {"ship", "fetch"}}, "wait_seconds": 10})
		if err != nil || res.StatusCode >= 300 {
			<-sem
			if err == nil && res.StatusCode != 204 {
				log.Printf("poll: %d %s", res.StatusCode, raw)
				time.Sleep(time.Second) // 503 Retry-After: back off
			}
			if err != nil {
				log.Printf("poll: %v", err)
				time.Sleep(500 * time.Millisecond)
			}
			continue
		}
		var task struct {
			ID             string          `json:"id"`
			Tool           string          `json:"tool"`
			Input          json.RawMessage `json:"input"`
			IdempotencyKey string          `json:"idempotency_key"`
			FencingToken   int64           `json:"fencing_token"`
		}
		if err := json.Unmarshal(raw, &task); err != nil {
			<-sem
			continue
		}
		go func() {
			defer func() { <-sem }()
			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			go func() { // heartbeat
				t := time.NewTicker(500 * time.Millisecond)
				defer t.Stop()
				for {
					select {
					case <-ctx.Done():
						return
					case <-t.C:
						_, _, _ = post("/v1/tasks/"+task.ID+"/heartbeat", map[string]any{"fencing_token": task.FencingToken})
					}
				}
			}()
			out, kind, msg := callEffect(ctx, effectsURL, task.Tool, task.IdempotencyKey, task.Input)
			body := map[string]any{"fencing_token": task.FencingToken}
			path := "/v1/tasks/" + task.ID + "/complete"
			if kind != "" {
				path = "/v1/tasks/" + task.ID + "/fail"
				body["kind"], body["error"] = kind, map[string]any{"code": "effects_" + kind, "message": msg}
			} else {
				body["output"] = out
			}
			for i := 0; i < 20; i++ {
				res, raw, err := post(path, body)
				if err == nil && (res.StatusCode < 500) {
					if res.StatusCode >= 300 {
						log.Printf("report %s: %d %s", task.ID, res.StatusCode, raw)
					}
					return
				}
				time.Sleep(500 * time.Millisecond)
			}
		}()
	}
}

func callEffect(ctx context.Context, base, tool, key string, input json.RawMessage) (json.RawMessage, string, string) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "POST", base+"/tool/"+tool, bytes.NewReader(input))
	req.Header.Set("Idempotency-Key", key)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, "ambiguous", "timeout"
		}
		var op *net.OpError
		if errors.As(err, &op) && op.Op == "dial" {
			return nil, "not_processed", err.Error() // never sent
		}
		return nil, "ambiguous", err.Error()
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	switch {
	case res.StatusCode == 503:
		return nil, "not_processed", "busy"
	case res.StatusCode >= 500:
		return nil, "ambiguous", fmt.Sprintf("status %d", res.StatusCode)
	case res.StatusCode >= 400:
		return nil, "permanent", string(raw)
	}
	return raw, "", ""
}
