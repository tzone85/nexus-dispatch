package state

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"time"
)

// eventsLenientEnv lets operators opt back into the legacy "silently
// skip corrupted JSONL lines" behaviour during emergency recovery
// (e.g. a half-written event from a crashed run). Default is strict
// because the projection store, retry counter, metrics aggregator, and
// resume logic all derive their truth from events.jsonl — silent
// corruption would let the system run on a degraded view of state
// without anyone noticing.
const eventsLenientEnv = "NXD_EVENTS_LENIENT"

// FileStore is a file-based append-only event store using JSONL format.
// It maintains an in-memory, stat-validated cache with secondary indexes by
// EventType and StoryID so repeated List/Count calls on the monitor tick,
// web snapshot, and dashboard activity feed avoid re-scanning and
// re-unmarshaling the full JSONL file.
type FileStore struct {
	path     string
	file     *os.File
	mu       sync.RWMutex
	OnAppend func(Event) // optional callback invoked after each append

	cacheLoaded   bool
	cachedSize    int64
	cachedModTime time.Time
	cachedLenient bool
	events        []Event
	byType        map[EventType][]int
	byStory       map[string][]int
}

// NewFileStore creates a new FileStore that persists events to the given path.
func NewFileStore(path string) (*FileStore, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	return &FileStore{path: path, file: f}, nil
}

// Append writes a single event to the end of the JSONL file. If OnAppend is
// set, the callback is invoked after a successful write.
func (fs *FileStore) Append(event Event) error {
	fs.mu.Lock()
	defer fs.mu.Unlock()

	data, err := json.Marshal(event)
	if err != nil {
		return err
	}
	line := append(data, '\n')
	if _, err = fs.file.Write(line); err != nil {
		return err
	}

	if fs.cacheLoaded {
		info, statErr := fs.file.Stat()
		if statErr == nil && info.Size() == fs.cachedSize+int64(len(line)) {
			cached := normalizeCachedEvent(event)
			idx := len(fs.events)
			fs.events = append(fs.events, cached)
			fs.byType[cached.Type] = append(fs.byType[cached.Type], idx)
			if cached.StoryID != "" {
				fs.byStory[cached.StoryID] = append(fs.byStory[cached.StoryID], idx)
			}
			fs.cachedSize = info.Size()
			fs.cachedModTime = info.ModTime()
		} else {
			// External write or stat error: force a clean reload on next read.
			fs.cacheLoaded = false
		}
	}

	if fs.OnAppend != nil {
		fs.OnAppend(event)
	}
	return nil
}

// List reads all events from the file and returns those matching the filter.
func (fs *FileStore) List(filter EventFilter) ([]Event, error) {
	var out []Event
	err := fs.withCache(func() {
		out = fs.listLocked(filter)
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Count returns the number of events matching the filter.
func (fs *FileStore) Count(filter EventFilter) (int, error) {
	var n int
	err := fs.withCache(func() {
		n = fs.countLocked(filter)
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

// Close closes the underlying file handle.
func (fs *FileStore) Close() error {
	return fs.file.Close()
}

// withCache ensures the in-memory cache matches the on-disk file and runs fn
// while holding at least a read lock. Warm hits take only an RLock so
// concurrent readers proceed in parallel without blocking one another.
func (fs *FileStore) withCache(fn func()) error {
	lenient := os.Getenv(eventsLenientEnv) != ""
	info, err := os.Stat(fs.path)
	if err != nil {
		return err
	}

	fs.mu.RLock()
	if fs.cacheValidLocked(info, lenient) {
		fn()
		fs.mu.RUnlock()
		return nil
	}
	fs.mu.RUnlock()

	fs.mu.Lock()
	defer fs.mu.Unlock()

	// Re-stat under the write lock in case another goroutine appended or reloaded.
	info, err = os.Stat(fs.path)
	if err != nil {
		return err
	}
	if !fs.cacheValidLocked(info, lenient) {
		if err := fs.reloadLocked(info, lenient); err != nil {
			return err
		}
	}
	fn()
	return nil
}

func (fs *FileStore) cacheValidLocked(info os.FileInfo, lenient bool) bool {
	return fs.cacheLoaded &&
		fs.cachedLenient == lenient &&
		info.Size() == fs.cachedSize &&
		info.ModTime().Equal(fs.cachedModTime)
}

func (fs *FileStore) reloadLocked(info os.FileInfo, lenient bool) error {
	f, err := os.Open(fs.path)
	if err != nil {
		return err
	}
	defer f.Close()

	var events []Event
	byType := make(map[EventType][]int)
	byStory := make(map[string][]int)

	scanner := bufio.NewScanner(f)
	// Event payloads embed unbounded tool output — a QA/build failure records the
	// full `go build`/`go test ./...` combined output in the STORY_QA_FAILED
	// feedback, which routinely exceeds bufio.Scanner's default 64 KB token cap.
	// Without a raised buffer, one oversized line makes scanner.Err() return
	// bufio.ErrTooLong and the ENTIRE event log becomes unreadable (List/Count
	// fail), stalling attempt-counting, escalation, reporting, and the dashboard.
	// NXD_EVENTS_LENIENT does not rescue this — it only skips per-line JSON
	// parse errors inside the loop, not a buffer overflow. Match the ceiling the
	// other JSONL readers already use (trace/metrics 1 MB, sanitize 4 MB).
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		raw := scanner.Bytes()
		// Skip wholly blank lines without surfacing them as corruption —
		// editors sometimes leave a trailing newline.
		if len(raw) == 0 {
			continue
		}
		var evt Event
		if err := json.Unmarshal(raw, &evt); err != nil {
			if lenient {
				continue
			}
			return fmt.Errorf(
				"events.jsonl line %d is corrupt: %w (set %s=1 to skip corrupt lines)",
				lineNo, err, eventsLenientEnv,
			)
		}
		idx := len(events)
		events = append(events, evt)
		byType[evt.Type] = append(byType[evt.Type], idx)
		if evt.StoryID != "" {
			byStory[evt.StoryID] = append(byStory[evt.StoryID], idx)
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}

	fs.events = events
	fs.byType = byType
	fs.byStory = byStory
	fs.cachedSize = info.Size()
	fs.cachedModTime = info.ModTime()
	fs.cachedLenient = lenient
	fs.cacheLoaded = true
	return nil
}

func (fs *FileStore) listLocked(filter EventFilter) []Event {
	// Fast path: unfiltered read (full or tail).
	if filter.Type == "" && filter.AgentID == "" && filter.StoryID == "" && filter.After.IsZero() {
		src := fs.events
		if filter.Limit > 0 && len(src) > filter.Limit {
			src = src[len(src)-filter.Limit:]
		}
		if len(src) == 0 {
			return nil
		}
		out := make([]Event, len(src))
		copy(out, src)
		return out
	}

	// Pick the narrowest secondary index when available.
	var indices []int
	useIndex := false
	if filter.StoryID != "" {
		indices = fs.byStory[filter.StoryID]
		useIndex = true
	} else if filter.Type != "" {
		indices = fs.byType[filter.Type]
		useIndex = true
	}

	// When Limit > 0, walk backwards from the tail so we stop after Limit
	// matches instead of scanning and allocating every earlier match.
	if filter.Limit > 0 {
		out := make([]Event, 0, filter.Limit)
		if useIndex {
			for i := len(indices) - 1; i >= 0 && len(out) < filter.Limit; i-- {
				evt := fs.events[indices[i]]
				if eventMatchesFilter(evt, filter) {
					out = append(out, evt)
				}
			}
		} else {
			for i := len(fs.events) - 1; i >= 0 && len(out) < filter.Limit; i-- {
				evt := fs.events[i]
				if eventMatchesFilter(evt, filter) {
					out = append(out, evt)
				}
			}
		}
		// Restore chronological order (oldest-to-newest).
		for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
			out[i], out[j] = out[j], out[i]
		}
		if len(out) == 0 {
			return nil
		}
		return out
	}

	var out []Event
	if useIndex {
		if filter.AgentID == "" && filter.After.IsZero() &&
			(filter.StoryID == "" || filter.Type == "") {
			// Every indexed entry is a guaranteed match; pre-size once.
			if len(indices) == 0 {
				return nil
			}
			out = make([]Event, len(indices))
			for i, idx := range indices {
				out[i] = fs.events[idx]
			}
			return out
		}
		for _, idx := range indices {
			evt := fs.events[idx]
			if eventMatchesFilter(evt, filter) {
				out = append(out, evt)
			}
		}
		return out
	}

	for _, evt := range fs.events {
		if eventMatchesFilter(evt, filter) {
			out = append(out, evt)
		}
	}
	return out
}

func (fs *FileStore) countLocked(filter EventFilter) int {
	var n int
	switch {
	case filter.Type == "" && filter.AgentID == "" && filter.StoryID == "" && filter.After.IsZero():
		n = len(fs.events)
	case filter.StoryID != "" && filter.Type == "" && filter.AgentID == "" && filter.After.IsZero():
		n = len(fs.byStory[filter.StoryID])
	case filter.Type != "" && filter.StoryID == "" && filter.AgentID == "" && filter.After.IsZero():
		n = len(fs.byType[filter.Type])
	case filter.StoryID != "":
		for _, idx := range fs.byStory[filter.StoryID] {
			if eventMatchesFilter(fs.events[idx], filter) {
				n++
			}
		}
	case filter.Type != "":
		for _, idx := range fs.byType[filter.Type] {
			if eventMatchesFilter(fs.events[idx], filter) {
				n++
			}
		}
	default:
		for _, evt := range fs.events {
			if eventMatchesFilter(evt, filter) {
				n++
			}
		}
	}
	if filter.Limit > 0 && n > filter.Limit {
		n = filter.Limit
	}
	return n
}

func eventMatchesFilter(evt Event, filter EventFilter) bool {
	if filter.Type != "" && evt.Type != filter.Type {
		return false
	}
	if filter.AgentID != "" && evt.AgentID != filter.AgentID {
		return false
	}
	if filter.StoryID != "" && evt.StoryID != filter.StoryID {
		return false
	}
	if !filter.After.IsZero() && !evt.Timestamp.After(filter.After) {
		return false
	}
	return true
}

func normalizeCachedEvent(evt Event) Event {
	evt.Timestamp = evt.Timestamp.Round(0)
	if len(evt.Payload) == 0 {
		evt.Payload = nil
	} else {
		cp := make([]byte, len(evt.Payload))
		copy(cp, evt.Payload)
		evt.Payload = cp
	}
	return evt
}
