package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"runtime"
	"sync"
	"time"
)

var startTime = time.Now()

var (
	bindAddr    string
	port        int
	interval    time.Duration
	stripPrefix string

	cacheMutex  sync.RWMutex
	cachedStats AllStats
	cachedWant  want // Optional sections cachedStats holds
	lastFetch   time.Time

	subsMutex    sync.Mutex
	subs         = make(map[*subscriber]struct{})
	tickerActive bool
	Version      = "dev"
)

// subscriber is one connected /stream client and the optional sections it
// asked for.
type subscriber struct {
	ch   chan []byte
	want want
}

func init() {
	flag.StringVar(&bindAddr, "host", "127.0.0.1", "Host address to bind the HTTP server to")
	flag.IntVar(&port, "port", 5008, "Port to run the HTTP server on")
	flag.DurationVar(&interval, "interval", 1*time.Second, "Interval for caching and streaming stats")
	flag.StringVar(&stripPrefix, "strip-prefix", "", "Prefix string to strip from docker container names")
}

// cacheFresh reports whether a fetch is young enough to be reused. The buffer
// guards against a race with lazyTicker.
func cacheFresh(fetched time.Time) bool {
	return time.Since(fetched) < interval-(100*time.Millisecond)
}

// ensureCache returns a snapshot covering every optional section in w,
// collecting only what is stale or missing. Protects against stampedes.
func ensureCache(w want) AllStats {
	cacheMutex.RLock()
	st, have, lf := cachedStats, cachedWant, lastFetch
	cacheMutex.RUnlock()

	// If cache is fresh and already holds everything asked for, return it
	if cacheFresh(lf) && have.covers(w) {
		return st
	}

	// Never replace a section that connected streams still rely on
	w = w.merge(wantedBySubs())

	// Double-checked locking
	cacheMutex.Lock()
	defer cacheMutex.Unlock()

	if cacheFresh(lastFetch) && cachedWant.covers(w) {
		return cachedStats
	}

	stats := collect(w)
	cachedStats = stats
	cachedWant = w
	lastFetch = time.Now()

	return stats
}

// wantAll asks for every optional section, i.e. the full snapshot.
var wantAll = want{containers: containerFilter{all: true}, docker: true}

func getMonitorStats() MonitorStats {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)

	return MonitorStats{
		MemoryMB:   round2(float64(m.Sys) / 1024 / 1024),
		Uptime:     uint64(time.Since(startTime).Seconds()),
		Version:    Version,
		Goroutines: runtime.NumGoroutine(),
	}
}

// collect aggregates the base stats plus the optional sections in w, immediately
func collect(w want) AllStats {
	var all AllStats
	all.Timestamp = time.Now().UnixMilli()

	if sys, err := getSystemStats(); err == nil {
		all.System = sys
	}

	if dcs, err := listContainers(); err == nil {
		all.ContainerCounts = containerCounts(dcs)
		if !w.containers.none() {
			all.Containers = containerStats(dcs, w.containers)
		}
	}

	if w.docker {
		all.DockerProcs = getDockerProcesses()
	}

	if hInfo, err := getHostInfo(); err == nil {
		all.Host = hInfo
	}

	all.Monitor = getMonitorStats()

	return all
}

// wantedBySubs returns the union of the optional sections asked for by the
// connected streams. Callers must hold subsMutex.
func wantedBySubs() want {
	var w want
	for s := range subs {
		w = w.merge(s.want)
	}
	return w
}

// runLazyTicker runs only while there is at least 1 stream connected
func runLazyTicker() {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		<-ticker.C

		// Stopping is decided under the same lock as registering, so a client
		// arriving as the last one leaves can never start a second ticker.
		subsMutex.Lock()
		if len(subs) == 0 {
			tickerActive = false
			subsMutex.Unlock()
			return // Terminate the background loop if no clients
		}
		w := wantedBySubs()
		subsMutex.Unlock()

		// One fetch for everyone: the union of what all streams asked for
		all := collect(w)

		cacheMutex.Lock()
		cachedStats = all
		cachedWant = w
		lastFetch = time.Now()
		cacheMutex.Unlock()

		subsMutex.Lock()
		payloads := make(map[string][]byte)
		for s := range subs {
			// Joined mid-fetch and asks for something this snapshot lacks; it
			// already got a matching snapshot on connect.
			if !w.covers(s.want) {
				continue
			}
			d, ok := payloads[s.want.key()]
			if !ok {
				var err error
				if d, err = streamPayload(all, s.want, false); err != nil {
					continue
				}
				payloads[s.want.key()] = d
			}
			select {
			case s.ch <- d: // Non-blocking send
			default:
			}
		}
		subsMutex.Unlock()
	}
}

func handleStats(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")

	stats := ensureCache(want{}).System
	if err := json.NewEncoder(w).Encode(stats); err != nil {
		log.Printf("Error encoding stats: %v", err)
	}
}

func handleContainers(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")

	conts := ensureCache(want{containers: containerFilter{all: true}}).Containers
	if err := json.NewEncoder(w).Encode(conts); err != nil {
		log.Printf("Error encoding containers: %v", err)
	}
}

func handleAll(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")

	all := ensureCache(wantAll)
	if err := json.NewEncoder(w).Encode(all); err != nil {
		log.Printf("Error encoding all stats: %v", err)
	}
}

func handleStream(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("Access-Control-Allow-Origin", "*")

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "Streaming unsupported", http.StatusInternalServerError)
		return
	}

	// Register subscriber
	sub := &subscriber{ch: make(chan []byte, 1), want: parseWant(r.URL.Query())}
	subsMutex.Lock()
	subs[sub] = struct{}{}
	if !tickerActive {
		tickerActive = true
		go runLazyTicker()
	}
	subsMutex.Unlock()

	defer func() {
		subsMutex.Lock()
		delete(subs, sub)
		subsMutex.Unlock()
		close(sub.ch)
	}()

	// Flush initial state immediately, with the host info that later events leave out
	initData, _ := streamPayload(ensureCache(sub.want), sub.want, true)
	fmt.Fprintf(w, "data: %s\n\n", initData)
	flusher.Flush()

	notify := r.Context().Done()

	for {
		select {
		case <-notify:
			return // Client disconnected
		case data := <-sub.ch:
			// Ensure it writes cleanly
			_, err := fmt.Fprintf(w, "data: %s\n\n", data)
			if err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func main() {
	showVersion := flag.Bool("version", false, "Show version and exit")
	flag.BoolVar(showVersion, "v", false, "Show version and exit (shorthand)")
	flag.Parse()

	if *showVersion {
		fmt.Printf("Litebin Stats Monitor %s\n", Version)
		return
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/stats", handleStats)
	mux.HandleFunc("/containers", handleContainers)
	mux.HandleFunc("/all", handleAll)
	mux.HandleFunc("/stream", handleStream)

	addr := fmt.Sprintf("%s:%d", bindAddr, port)
	log.Printf("Starting Litebin Stats Monitor on http://%s with interval %v", addr, interval)

	server := &http.Server{
		Addr:    addr,
		Handler: mux,
	}

	if err := server.ListenAndServe(); err != nil {
		log.Fatalf("Server failed: %v", err)
	}
}
