package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

// TestMain points the monitor at a fake Docker API for the whole package, so
// the tests do not depend on a Docker daemon being reachable.
func TestMain(m *testing.M) {
	type dockerContainerDTO struct {
		Id    string   `json:"Id"`
		Names []string `json:"Names"`
		State string   `json:"State"`
	}

	var dcs []dockerContainerDTO
	for i, c := range []struct{ name, state string }{
		{"l8b-dashboard", "running"},
		{"l8b-caddy", "running"},
		{"l8b-orchestrator", "running"},
		{"l8b-myapp", "exited"},
		{"l8b-du-abc123", "exited"},
	} {
		dcs = append(dcs, dockerContainerDTO{fmt.Sprintf("%064x", i), []string{"/" + c.name}, c.state})
	}
	list, err := json.Marshal(dcs)
	if err != nil {
		fmt.Fprintln(os.Stderr, "marshal containers:", err)
		os.Exit(1)
	}

	// Works out to 23.3% CPU (an awkward value, to see the rounding) and 1024 bytes of memory.
	const stats = `{"cpu_stats":{"cpu_usage":{"total_usage":333},"system_cpu_usage":2000,"online_cpus":1},` +
		`"precpu_stats":{"cpu_usage":{"total_usage":100},"system_cpu_usage":1000},` +
		`"memory_stats":{"usage":2048,"stats":{"inactive_file":1024}}}`

	docker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/containers/json"):
			w.Write(list)
		case strings.HasSuffix(r.URL.Path, "/stats"):
			io.WriteString(w, stats)
		default:
			http.NotFound(w, r)
		}
	}))

	// The Linux client dials the docker socket whatever the endpoint says, so
	// both have to be swapped for a plain HTTP one.
	dockerEndpoint, dockerClient = docker.URL, docker.Client()

	code := m.Run()

	// Left swapped: background fetches may still be reading them, and the
	// process exits here anyway.
	docker.Close()
	os.Exit(code)
}

// newStreamServer starts a /stream test server and makes sure its ticker has
// stopped again before the next test touches the package globals.
func newStreamServer(t *testing.T) *httptest.Server {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(handleStream))
	t.Cleanup(func() {
		srv.Close()
		for i := 0; ; i++ {
			subsMutex.Lock()
			active := tickerActive
			subsMutex.Unlock()
			if !active {
				return
			}
			if i > 500 {
				t.Fatal("ticker never stopped after its last client left")
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
	return srv
}

// getJSON fetches url and decodes its JSON body.
func getJSON(t *testing.T, url string) map[string]json.RawMessage {
	t.Helper()

	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()

	var body map[string]json.RawMessage
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode %s: %v", url, err)
	}
	return body
}

// firstEvents fetches a /stream url and decodes its first n SSE events.
func firstEvents(t *testing.T, url string, n int) []map[string]json.RawMessage {
	t.Helper()

	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()

	events := make([]map[string]json.RawMessage, 0, n)
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() && len(events) < n {
		data := strings.TrimPrefix(scanner.Text(), "data: ")
		if data == scanner.Text() {
			continue
		}
		var event map[string]json.RawMessage
		if err := json.Unmarshal([]byte(data), &event); err != nil {
			t.Fatalf("decode event from %s: %v", url, err)
		}
		events = append(events, event)
	}
	if len(events) < n {
		t.Fatalf("got %d of %d events on %s", len(events), n, url)
	}
	return events
}

// firstEvent fetches a /stream url and decodes the first SSE event.
func firstEvent(t *testing.T, url string) map[string]json.RawMessage {
	return firstEvents(t, url, 1)[0]
}

func sortedKeys(m map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func rowNames(t *testing.T, raw json.RawMessage) []string {
	t.Helper()

	var rows []ContainerStats
	if err := json.Unmarshal(raw, &rows); err != nil {
		t.Fatalf("decode containers %s: %v", raw, err)
	}
	names := make([]string, 0, len(rows))
	for _, r := range rows {
		names = append(names, r.Name)
	}
	sort.Strings(names)
	return names
}

// /stream carries the base sections for everyone; container and docker
// details are opt-in through the query string.
func TestStreamSections(t *testing.T) {
	srv := newStreamServer(t)

	base := []string{"container_counts", "host", "monitor", "system", "timestamp"}
	withRows := []string{"container_counts", "containers", "host", "monitor", "system", "timestamp"}
	withDocker := []string{"container_counts", "docker_procs", "host", "monitor", "system", "timestamp"}

	cases := []struct {
		name  string
		query string
		keys  []string // Exactly the keys on the wire
		rows  []string // Container names on the wire
	}{
		{"base", "", base, nil},
		{"all containers", "?containers=all", withRows,
			[]string{"l8b-caddy", "l8b-dashboard", "l8b-du-abc123", "l8b-myapp", "l8b-orchestrator"}},
		{"named containers", "?containers=caddy,myapp", withRows,
			[]string{"l8b-caddy", "l8b-myapp"}},
		{"no match", "?containers=nope", withRows, []string{}},
		{"docker", "?docker_procs=1", withDocker, nil},
	}

	for _, c := range cases {
		event := firstEvent(t, srv.URL+"/stream"+c.query)

		if got := sortedKeys(event); !reflect.DeepEqual(got, c.keys) {
			t.Errorf("%s: keys = %v, want %v", c.name, got, c.keys)
		}

		var counts ContainerCounts
		if err := json.Unmarshal(event["container_counts"], &counts); err != nil || counts != (ContainerCounts{Running: 3, Sleeping: 2}) {
			t.Errorf("%s: container_counts = %s, want 3 running and 2 sleeping", c.name, event["container_counts"])
		}

		if c.rows != nil {
			if got := rowNames(t, event["containers"]); !reflect.DeepEqual(got, c.rows) {
				t.Errorf("%s: rows = %v, want %v", c.name, got, c.rows)
			}
		}
	}

	// Requested rows are the live ones, not just the list.
	event := firstEvent(t, srv.URL+"/stream?containers=dashboard")
	var rows []ContainerStats
	if err := json.Unmarshal(event["containers"], &rows); err != nil || len(rows) != 1 {
		t.Fatalf("dashboard rows = %s", event["containers"])
	}
	if rows[0].CPU != 23.3 || rows[0].Memory != 1024 {
		t.Errorf("dashboard row = %+v, want 23.3%% CPU and 1024 bytes of memory", rows[0])
	}
}

// The static host fields go out on a connection's first event only; the
// uptime keeps flowing.
func TestStreamHostOnlyOnce(t *testing.T) {
	oldInterval := interval
	t.Cleanup(func() { interval = oldInterval })
	interval = 20 * time.Millisecond

	srv := newStreamServer(t)
	events := firstEvents(t, srv.URL+"/stream", 3)

	for i, event := range events {
		var host map[string]json.RawMessage
		if err := json.Unmarshal(event["host"], &host); err != nil {
			t.Fatalf("decode host %s: %v", event["host"], err)
		}

		// Which static fields exist depends on the machine, so only check
		// that the first event carries them and the later ones carry none.
		got := sortedKeys(host)
		if i == 0 {
			for _, k := range []string{"hostname", "platform", "uptime"} {
				if _, ok := host[k]; !ok {
					t.Errorf("first event: host is missing %q in %v", k, got)
				}
			}
			continue
		}
		if !reflect.DeepEqual(got, []string{"uptime"}) {
			t.Errorf("event %d: host keys = %v, want just uptime", i, got)
		}
	}
}

// The snapshot endpoints keep serving the full picture.
func TestSnapshotHandlers(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/stats", handleStats)
	mux.HandleFunc("/containers", handleContainers)
	mux.HandleFunc("/all", handleAll)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	want := []string{"container_counts", "containers", "docker_procs", "host", "monitor", "system", "timestamp"}
	all := getJSON(t, srv.URL+"/all")
	if got := sortedKeys(all); !reflect.DeepEqual(got, want) {
		t.Errorf("/all keys = %v, want %v", got, want)
	}
	if rows := rowNames(t, all["containers"]); len(rows) != 5 {
		t.Errorf("/all containers = %v, want all 5", rows)
	}

	want = []string{"cpu_avg", "cpu_burst", "disk", "load", "ram", "swap"}
	if got := sortedKeys(getJSON(t, srv.URL+"/stats")); !reflect.DeepEqual(got, want) {
		t.Errorf("/stats keys = %v, want %v", got, want)
	}
}

// countEvents reads an SSE body for window and returns how many events landed.
func countEvents(body io.Reader, window time.Duration) int {
	scanner := bufio.NewScanner(body)
	deadline := time.Now().Add(window)

	n := 0
	for scanner.Scan() && time.Now().Before(deadline) {
		if strings.HasPrefix(scanner.Text(), "data: ") {
			n++
		}
	}
	return n
}

// A client connecting in the same tick that another one disconnects must not
// start a second ticker, which would double the fetch rate until every client
// is gone.
func TestLazyTickerStaysSingle(t *testing.T) {
	oldInterval := interval
	t.Cleanup(func() { interval = oldInterval })
	interval = 20 * time.Millisecond

	srv := newStreamServer(t)

	// Every client leaves before the next one arrives, so the subscriber
	// count keeps dropping to zero between ticks.
	for i := 0; i < 50; i++ {
		resp, err := http.Get(srv.URL)
		if err != nil {
			t.Fatalf("connect %d: %v", i, err)
		}
		resp.Body.Close()
	}

	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer resp.Body.Close()

	// One ticker delivers one event per interval to the last client.
	const window = 600 * time.Millisecond
	max := int(window/interval) + 1
	if got := countEvents(resp.Body, window); got > max*3/2 {
		t.Errorf("got %d events in %v at a %v interval: more than one ticker is running", got, window, interval)
	}
}
