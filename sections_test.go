package main

import (
	"encoding/json"
	"math"
	"net/url"
	"reflect"
	"sort"
	"testing"
)

var allContainers = containerFilter{all: true}

func names(list ...string) containerFilter {
	return containerFilter{names: list}
}

func TestParseWant(t *testing.T) {
	cases := []struct {
		query string
		want  want
	}{
		{"", want{}},
		{"containers=", want{}},
		{"containers=,,", want{}},
		{"containers=all", want{containers: allContainers}},
		{"containers=1", want{containers: allContainers}},
		{"containers=TRUE", want{containers: allContainers}},
		{"containers=%20Caddy%20,Dashboard-2,", want{containers: names("caddy", "dashboard-2")}},
		{"docker_procs=1", want{docker: true}},
		{"docker_procs=0", want{}},
		{"containers=caddy&docker_procs=yes", want{containers: names("caddy"), docker: true}},
	}

	for _, c := range cases {
		q, err := url.ParseQuery(c.query)
		if err != nil {
			t.Fatalf("parse %q: %v", c.query, err)
		}
		if got := parseWant(q); !reflect.DeepEqual(got, c.want) {
			t.Errorf("parseWant(%q) = %+v, want %+v", c.query, got, c.want)
		}
	}
}

func TestCovers(t *testing.T) {
	cases := []struct {
		name       string
		have, want want
		covers     bool
	}{
		{"base over base", want{}, want{}, true},
		{"base lacks docker", want{}, want{docker: true}, false},
		{"base lacks rows", want{}, want{containers: names("caddy")}, false},
		{"all over names", want{containers: allContainers}, want{containers: names("caddy", "dashboard")}, true},
		{"all over all", want{containers: allContainers}, want{containers: allContainers}, true},
		{"names lack all", want{containers: names("caddy")}, want{containers: allContainers}, false},
		{"superset over subset", want{containers: names("caddy", "dashboard")}, want{containers: names("dashboard")}, true},
		{"subset lacks the rest", want{containers: names("caddy")}, want{containers: names("caddy", "dashboard")}, false},
		{"shorter name covers longer", want{containers: names("dash")}, want{containers: names("dashboard")}, true},
		{"longer name lacks shorter", want{containers: names("dashboard")}, want{containers: names("dash")}, false},
		{"docker not asked for", want{docker: true}, want{}, true},
	}

	for _, c := range cases {
		if got := c.have.covers(c.want); got != c.covers {
			t.Errorf("%s: covers = %v, want %v", c.name, got, c.covers)
		}
	}
}

func TestMerge(t *testing.T) {
	cases := []struct {
		name   string
		a, b   want
		merged want
	}{
		{"nothing", want{}, want{}, want{}},
		{"names deduplicated", want{containers: names("caddy")}, want{containers: names("caddy", "dashboard")}, want{containers: names("caddy", "dashboard")}},
		{"all wins", want{containers: names("caddy")}, want{containers: allContainers}, want{containers: allContainers}},
		{"docker union", want{docker: true}, want{}, want{docker: true}},
	}

	for _, c := range cases {
		if got := c.a.merge(c.b); !reflect.DeepEqual(got, c.merged) {
			t.Errorf("%s: merge = %+v, want %+v", c.name, got, c.merged)
		}
	}
}

func TestStreamPayload(t *testing.T) {
	all := AllStats{
		ContainerCounts: &ContainerCounts{Running: 1, Sleeping: 2},
		Containers: []ContainerStats{
			{Name: "l8b-dashboard", Status: "running", CPU: 1.5, Memory: 2048},
			{Name: "l8b-caddy", Status: "exited"},
			{Name: "l8b-du-123", Status: "exited"},
		},
		DockerProcs: DockerProcesses{TotalRAM: 4096},
	}

	cases := []struct {
		name string
		want want
		keys []string // Exactly the keys on the wire
		rows []string // Container names on the wire; nil when not asked for
	}{
		{
			"base", want{},
			[]string{"container_counts", "host", "monitor", "system", "timestamp"}, nil,
		},
		{
			"all containers", want{containers: allContainers},
			[]string{"container_counts", "containers", "host", "monitor", "system", "timestamp"},
			[]string{"l8b-caddy", "l8b-dashboard", "l8b-du-123"},
		},
		{
			"named containers", want{containers: names("DASH")},
			[]string{"container_counts", "containers", "host", "monitor", "system", "timestamp"},
			[]string{"l8b-dashboard"},
		},
		{
			"no match is an empty list", want{containers: names("nope")},
			[]string{"container_counts", "containers", "host", "monitor", "system", "timestamp"},
			[]string{},
		},
		{
			"docker", want{docker: true},
			[]string{"container_counts", "docker_procs", "host", "monitor", "system", "timestamp"}, nil,
		},
	}

	for _, c := range cases {
		data, err := streamPayload(all, c.want, true)
		if err != nil {
			t.Fatalf("%s: marshal: %v", c.name, err)
		}

		var event map[string]json.RawMessage
		if err := json.Unmarshal(data, &event); err != nil {
			t.Fatalf("%s: unmarshal %s: %v", c.name, data, err)
		}

		keys := make([]string, 0, len(event))
		for k := range event {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if !reflect.DeepEqual(keys, c.keys) {
			t.Errorf("%s: keys = %v, want %v", c.name, keys, c.keys)
		}

		if c.rows == nil {
			continue
		}

		var rows []ContainerStats
		if err := json.Unmarshal(event["containers"], &rows); err != nil {
			t.Fatalf("%s: unmarshal containers %s: %v", c.name, event["containers"], err)
		}
		got := make([]string, 0, len(rows))
		for _, r := range rows {
			got = append(got, r.Name)
		}
		sort.Strings(got)
		if !reflect.DeepEqual(got, c.rows) {
			t.Errorf("%s: rows = %v, want %v", c.name, got, c.rows)
		}
	}
}

// The snapshot endpoints keep their full shape regardless of the stream flags.
func TestAllStatsShape(t *testing.T) {
	data, err := json.Marshal(AllStats{})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	var event map[string]json.RawMessage
	if err := json.Unmarshal(data, &event); err != nil {
		t.Fatalf("unmarshal %s: %v", data, err)
	}

	for _, k := range []string{"system", "containers", "docker_procs", "host", "monitor", "timestamp"} {
		if _, ok := event[k]; !ok {
			t.Errorf("AllStats is missing %q in %s", k, data)
		}
	}
	if _, ok := event["container_counts"]; ok {
		t.Errorf("AllStats has container_counts without a container list in %s", data)
	}
}

func TestStreamPayloadHostOnce(t *testing.T) {
	all := AllStats{
		Host: HostInfo{Hostname: "fs1", OS: "linux", Platform: "debian", Uptime: 11842283, CPUModel: "Xeon", CPUCores: 1},
	}

	hostKeys := func(withHostInfo bool) []string {
		t.Helper()

		data, err := streamPayload(all, want{}, withHostInfo)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		var event struct {
			Host map[string]json.RawMessage `json:"host"`
		}
		if err := json.Unmarshal(data, &event); err != nil {
			t.Fatalf("unmarshal %s: %v", data, err)
		}
		return sortedKeys(event.Host)
	}

	want := []string{"cpuCores", "cpuModel", "hostname", "os", "platform", "uptime"}
	if got := hostKeys(true); !reflect.DeepEqual(got, want) {
		t.Errorf("first-event host keys = %v, want %v", got, want)
	}
	if got := hostKeys(false); !reflect.DeepEqual(got, []string{"uptime"}) {
		t.Errorf("later-event host keys = %v, want just uptime", got)
	}
}

func TestRound2(t *testing.T) {
	cases := map[float64]float64{
		12.878048780487806:  12.88,
		0.22733659204495224: 0.23,
		18.26171875:         18.26,
		20:                  20,
		0:                   0,
	}
	for in, want := range cases {
		if got := round2(in); got != want {
			t.Errorf("round2(%v) = %v, want %v", in, got, want)
		}
	}
}

// Every float on the wire is rounded, so it never carries more than two decimals.
func TestStatsAreRounded(t *testing.T) {
	assertRounded := func(v float64) {
		t.Helper()
		if scaled := v * 100; math.Abs(scaled-math.Round(scaled)) > 1e-6 {
			t.Errorf("%v has more than two decimals", v)
		}
	}

	stats, err := getSystemStats()
	if err != nil {
		t.Fatalf("getSystemStats: %v", err)
	}
	assertRounded(stats.CPUBurst)
	assertRounded(stats.CPUAvg)
	for _, l := range stats.Load {
		assertRounded(l)
	}
	assertRounded(getMonitorStats().MemoryMB)
}

func TestContainerCounts(t *testing.T) {
	dcs := []dockerContainer{
		{State: "running"}, {State: "Running"},
		{State: "exited"}, {State: "exited"}, {State: "paused"},
	}

	if got := containerCounts(dcs); got.Running != 2 || got.Sleeping != 3 {
		t.Errorf("containerCounts = %+v, want 2 running and 3 sleeping", *got)
	}
}
