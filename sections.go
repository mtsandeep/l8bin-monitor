package main

import (
	"encoding/json"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

// containerFilter selects which container rows a stream subscriber receives.
type containerFilter struct {
	all   bool
	names []string // Substrings matched case-insensitively; a row passes when its name contains any
}

func (f containerFilter) none() bool {
	return !f.all && len(f.names) == 0
}

// key identifies the filter so subscribers asking for the same rows share one
// marshalled payload per tick.
func (f containerFilter) key() string {
	switch {
	case f.none():
		return ""
	case f.all:
		return "*"
	}
	names := append([]string(nil), f.names...)
	sort.Strings(names)
	return strings.Join(names, ",")
}

// matches reports whether a container name passes the filter. Names are
// compared as lower-cased substrings, the same rule the landing page applies.
func (f containerFilter) matches(name string) bool {
	if f.all {
		return true
	}
	name = strings.ToLower(name)
	for _, n := range f.names {
		if strings.Contains(name, strings.ToLower(n)) {
			return true
		}
	}
	return false
}

// want is the set of optional sections a stream subscriber asked for.
type want struct {
	containers containerFilter
	docker     bool
}

// key identifies the want so subscribers asking for the same sections share
// one marshalled payload per tick.
func (w want) key() string {
	return w.containers.key() + "|docker=" + strconv.FormatBool(w.docker)
}

// merge returns the union of two wants.
func (w want) merge(o want) want {
	m := want{docker: w.docker || o.docker}

	switch {
	case w.containers.all || o.containers.all:
		m.containers.all = true
	default:
		seen := make(map[string]bool, len(w.containers.names)+len(o.containers.names))
		for _, names := range [][]string{w.containers.names, o.containers.names} {
			for _, n := range names {
				if !seen[n] {
					seen[n] = true
					m.containers.names = append(m.containers.names, n)
				}
			}
		}
	}

	return m
}

// covers reports whether a snapshot collected for have holds every section
// that w asks for.
func (have want) covers(w want) bool {
	if w.docker && !have.docker {
		return false
	}
	if w.containers.none() || have.containers.all {
		return true
	}
	if w.containers.all {
		return false
	}
	// A snapshot collected for name h already holds every row matching n,
	// because any name containing n contains h too.
	for _, n := range w.containers.names {
		if !have.containers.matches(n) {
			return false
		}
	}
	return true
}

// parseWant reads the optional-section flags from a /stream query string.
func parseWant(q url.Values) want {
	var w want

	raw := strings.ToLower(strings.TrimSpace(q.Get("containers")))
	switch raw {
	case "1", "true", "yes", "all", "*":
		w.containers.all = true
	case "":
	default:
		for _, n := range strings.Split(raw, ",") {
			if n = strings.TrimSpace(n); n != "" {
				w.containers.names = append(w.containers.names, n)
			}
		}
	}

	switch strings.ToLower(q.Get("docker_procs")) {
	case "1", "true", "yes":
		w.docker = true
	}

	return w
}

// streamHost picks the host section for a /stream event: the uptime on every
// event, the static details only on a connection's first one.
func streamHost(h HostInfo, withInfo bool) streamHostInfo {
	s := streamHostInfo{Uptime: h.Uptime}
	if withInfo {
		s.Hostname = h.Hostname
		s.OS = h.OS
		s.Platform = h.Platform
		s.CPUModel = h.CPUModel
		s.CPUCores = h.CPUCores
	}
	return s
}

// streamPayload marshals a snapshot for one subscriber, leaving out every
// optional section it did not ask for. The static host fields only go out
// when withHostInfo is set, i.e. on a connection's first event.
func streamPayload(all AllStats, w want, withHostInfo bool) ([]byte, error) {
	p := streamStats{
		System:          all.System,
		ContainerCounts: all.ContainerCounts,
		Host:            streamHost(all.Host, withHostInfo),
		Monitor:         all.Monitor,
		Timestamp:       all.Timestamp,
	}

	if !w.containers.none() {
		rows := make([]ContainerStats, 0, len(all.Containers))
		for _, c := range all.Containers {
			if w.containers.matches(c.Name) {
				rows = append(rows, c)
			}
		}
		p.Containers = &rows
	}

	if w.docker {
		p.DockerProcs = &all.DockerProcs
	}

	return json.Marshal(p)
}
