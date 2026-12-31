package telemetry

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/7c/gopm/internal/protocol"
)

func TestVictoriaMetricsEmitter_PushAndBasicAuth(t *testing.T) {
	var (
		mu       sync.Mutex
		gotAuth  string
		gotUser  string
		gotPass  string
		gotOK    bool
		gotBody  string
		gotPath  string
		received = make(chan struct{}, 1)
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		u, p, ok := r.BasicAuth()
		mu.Lock()
		gotAuth = r.Header.Get("Authorization")
		gotUser, gotPass, gotOK = u, p, ok
		gotBody = string(body)
		gotPath = r.URL.Path
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
		select {
		case received <- struct{}{}:
		default:
		}
	}))
	defer srv.Close()

	em, err := NewVictoriaMetricsEmitter(srv.URL+"/write", "testuser", "testpass", "gopm")
	if err != nil {
		t.Fatalf("NewVictoriaMetricsEmitter: %v", err)
	}
	defer em.Close()

	dc := DaemonCounters{
		RPCCallsByMethod: map[string]uint64{"list": 4},
		StateSaves:       9,
	}
	em.Emit([]protocol.ProcessInfo{sampleProcessInfo()}, 2*time.Minute, dc)

	select {
	case <-received:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for VictoriaMetrics POST")
	}

	mu.Lock()
	defer mu.Unlock()
	if gotPath != "/write" {
		t.Errorf("path = %q, want /write", gotPath)
	}
	if !gotOK || gotUser != "testuser" || gotPass != "testpass" || !strings.HasPrefix(gotAuth, "Basic ") {
		t.Errorf("unexpected basic auth: ok=%v user=%q pass=%q header=%q", gotOK, gotUser, gotPass, gotAuth)
	}
	for _, want := range []string{
		"gopm,host=",
		",name=worker-api,id=7,status=online",
		"pid=42i",
		"memory=104857600i",
		"gopm_daemon,host=",
		"state_saves=9i",
		"gopm_rpc,host=",
		"method=list calls=4i",
	} {
		if !strings.Contains(gotBody, want) {
			t.Errorf("body missing %q\nbody:\n%s", want, gotBody)
		}
	}
}

func TestVictoriaMetricsEmitter_NoAuthHeaderWhenUnset(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	em, err := NewVictoriaMetricsEmitter(srv.URL+"/write", "", "", "gopm")
	if err != nil {
		t.Fatalf("NewVictoriaMetricsEmitter: %v", err)
	}
	defer em.Close()

	if err := em.SendSync(context.Background(), []protocol.ProcessInfo{sampleProcessInfo()}, time.Minute, DaemonCounters{}); err != nil {
		t.Fatalf("SendSync: %v", err)
	}
	if gotAuth != "" {
		t.Errorf("expected no Authorization header when credentials omitted, got %q", gotAuth)
	}
}

func TestVictoriaMetricsEmitter_HTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	defer srv.Close()

	em, err := NewVictoriaMetricsEmitter(srv.URL+"/write", "bad", "creds", "gopm")
	if err != nil {
		t.Fatalf("NewVictoriaMetricsEmitter: %v", err)
	}
	defer em.Close()

	err = em.SendSync(context.Background(), []protocol.ProcessInfo{sampleProcessInfo()}, time.Minute, DaemonCounters{})
	if err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("expected HTTP 401 error, got: %v", err)
	}
}

func TestDualEmit_TelegrafAndVictoriaMetricsSimultaneously(t *testing.T) {
	tg, listener := newTestEmitter(t)
	defer tg.Close()
	defer listener.Close()

	vmReceived := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.WriteHeader(http.StatusNoContent)
		vmReceived <- string(body)
	}))
	defer srv.Close()

	vm, err := NewVictoriaMetricsEmitter(srv.URL+"/write", "", "", "gopm")
	if err != nil {
		t.Fatalf("NewVictoriaMetricsEmitter: %v", err)
	}
	defer vm.Close()

	procs := []protocol.ProcessInfo{sampleProcessInfo()}
	dc := DaemonCounters{RPCCallsByMethod: map[string]uint64{"ping": 2}}

	tg.Emit(procs, time.Minute, dc)
	vm.Emit(procs, time.Minute, dc)

	tgPayload := recv(t, listener)
	var vmPayload string
	select {
	case vmPayload = <-vmReceived:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for VictoriaMetrics payload")
	}

	if !strings.Contains(tgPayload, "gopm,name=worker-api") {
		t.Errorf("telegraf payload missing process line:\n%s", tgPayload)
	}
	if !strings.Contains(vmPayload, "gopm,host=") || !strings.Contains(vmPayload, ",name=worker-api") {
		t.Errorf("victoriametrics payload missing host-tagged process line:\n%s", vmPayload)
	}
}
