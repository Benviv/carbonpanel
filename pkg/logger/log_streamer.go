// SPDX-License-Identifier: MIT AND MPL-2.0
// This file includes DiscoPanel material under the MIT License,
// Copyright (c) 2025 Nicholas W. Heyer. The MIT license text is in LICENSE
// and still applies to that inherited material.
// Maintainer changes are licensed under the Mozilla Public License, v. 2.0.
// If a copy of the MPL was not distributed with this file, You can obtain
// one at https://mozilla.org/MPL/2.0/.

package logger

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/containerd/errdefs"
	"github.com/moby/moby/client"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// ContainerLogStream manages log streaming for a single container
type ContainerLogStream struct {
	containerID  string
	logs         []*v1.LogEntry
	mu           sync.RWMutex
	maxEntries   int
	cancelFunc   context.CancelFunc
	active       bool
	startPending bool

	// Availability is separate from the buffered log records.
	unavailable         bool
	availabilityChanged chan struct{}

	// The worker owns the highest observed timestamp and the number of
	// complete records consumed from its first position in source order.
	historyReady       bool
	historyWasEmpty    bool
	historyFailures    int
	lastTimestamp      time.Time
	lastTimestampCount int
	lastPartial        []byte
	stoppedHistory     *stoppedDockerLogProbe
	degradedTail       *degradedDockerTail
}

// LogStreamer manages log streaming for all containers
type LogStreamer struct {
	docker     *client.Client
	streams    map[string]*ContainerLogStream // containerID -> stream
	mu         sync.RWMutex
	log        *Logger
	maxEntries int
	// Wakes availability watchers that are waiting for a stopped stream to return.
	streamStarted chan struct{}

	subscribers map[string]map[chan *v1.LogEntry]bool // containerID -> set of subscriber channels
	subMu       sync.RWMutex                          // mutex for subscribers
	overflows   map[chan *v1.LogEntry]chan struct{}   // optional coalesced loss signal per subscriber

	// containerAliases maps a container ID that subscribers were originally
	// registered under to the ID their channels were later migrated to
	// (MINE-108). Without it, an unsubscribe issued after a container
	// recreation looks up the old key, finds nothing, and leaks the channel and
	// its forwarder goroutine forever.
	containerAliases map[string]string

	// clientResolver, when set, resolves the Docker client that owns a
	// container so log streaming can follow containers onto remote nodes.
	clientResolver LogClientResolver
}

// LogClientResolver resolves the Docker SDK client responsible for a container.
// It lets the streamer tail containers on non-local nodes (MINE-108). Returning
// (nil, nil) means "unknown — fall back to the local client".
type LogClientResolver interface {
	ResolveLogClient(ctx context.Context, containerID string) (*client.Client, error)
}

// NewLogStreamer creates a new log streamer
func NewLogStreamer(dockerClient *client.Client, log *Logger, maxEntriesPerContainer int) *LogStreamer {
	if maxEntriesPerContainer <= 0 {
		maxEntriesPerContainer = 10000 // Default to 10k entries per container
	}
	return &LogStreamer{
		docker:           dockerClient,
		streams:          make(map[string]*ContainerLogStream),
		log:              log,
		maxEntries:       maxEntriesPerContainer,
		streamStarted:    make(chan struct{}),
		subscribers:      make(map[string]map[chan *v1.LogEntry]bool),
		overflows:        make(map[chan *v1.LogEntry]chan struct{}),
		containerAliases: make(map[string]string),
	}
}

// SetClientResolver installs a resolver that lets the streamer target containers
// on remote nodes instead of always inspecting/tailing the local daemon.
func (ls *LogStreamer) SetClientResolver(r LogClientResolver) {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	ls.clientResolver = r
}

// StartStreaming starts streaming logs for a container
func (ls *LogStreamer) StartStreaming(containerID string) error {
	ls.mu.Lock()
	defer ls.mu.Unlock()

	stream := ls.streams[containerID]
	if stream == nil {
		stream = &ContainerLogStream{
			containerID: containerID,
			logs:        make([]*v1.LogEntry, 0, ls.maxEntries),
			maxEntries:  ls.maxEntries,
		}
		ls.streams[containerID] = stream
	}
	stream.mu.Lock()
	defer stream.mu.Unlock()
	if stream.active {
		stream.startPending = true
		return nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	stream.cancelFunc = cancel
	stream.active = true
	if stream.availabilityChanged == nil {
		stream.availabilityChanged = make(chan struct{})
		close(ls.streamStarted)
		ls.streamStarted = make(chan struct{})
	}
	go ls.streamLogs(ctx, stream)

	return nil
}

// StopStreaming stops streaming logs for a container and frees its log buffer
func (ls *LogStreamer) StopStreaming(containerID string) {
	ls.mu.Lock()
	defer ls.mu.Unlock()

	if stream, exists := ls.streams[containerID]; exists {
		stream.mu.Lock()
		if stream.cancelFunc != nil {
			stream.cancelFunc()
		}
		if stream.availabilityChanged != nil {
			close(stream.availabilityChanged)
			stream.availabilityChanged = nil
		}
		stream.logs = nil
		stream.mu.Unlock()
		delete(ls.streams, containerID)
	}
}

// RemoveContainer stops streaming, frees log buffers, and cleans up subscribers for a container
func (ls *LogStreamer) RemoveContainer(containerID string) {
	ls.StopStreaming(containerID)

	ls.subMu.Lock()
	if subs, exists := ls.subscribers[containerID]; exists {
		for ch := range subs {
			ls.closeSubscriberLocked(ch)
		}
		delete(ls.subscribers, containerID)
	}
	// Drop aliases that pointed at this now-removed container so the alias
	// table cannot grow without bound over a long-lived process.
	for old, target := range ls.containerAliases {
		if target == containerID {
			delete(ls.containerAliases, old)
		}
	}
	ls.subMu.Unlock()
}

// RemoveStream removes a container's log stream and cleans up its resources
func (ls *LogStreamer) RemoveStream(containerID string) {
	ls.RemoveContainer(containerID)
}

// CleanupContainer removes all log resources associated with a container
func (ls *LogStreamer) CleanupContainer(containerID string) {
	ls.RemoveContainer(containerID)
}

// WatchAvailability returns the current state and a notification that it may
// have changed. If the stream is absent, the notification wakes the caller on stream creation.
func (ls *LogStreamer) WatchAvailability(containerID string) (bool, <-chan struct{}) {
	ls.subMu.RLock()
	containerID = ls.resolveContainerIDLocked(containerID)
	ls.subMu.RUnlock()
	ls.mu.RLock()
	defer ls.mu.RUnlock()
	stream := ls.streams[containerID]
	if stream == nil {
		return false, ls.streamStarted
	}
	stream.mu.RLock()
	defer stream.mu.RUnlock()
	if stream.availabilityChanged == nil {
		return false, ls.streamStarted
	}
	return stream.unavailable, stream.availabilityChanged
}

func (stream *ContainerLogStream) setUnavailable(unavailable bool) bool {
	stream.mu.Lock()
	defer stream.mu.Unlock()
	if stream.availabilityChanged == nil || stream.unavailable == unavailable {
		return false
	}
	stream.unavailable = unavailable
	close(stream.availabilityChanged)
	stream.availabilityChanged = make(chan struct{})
	return true
}

// clientForContainer falls back to local only when the resolver cannot
// attribute the container. A failure resolving a known node is retried there.
func (ls *LogStreamer) clientForContainer(ctx context.Context, containerID string) (*client.Client, error) {
	ls.mu.RLock()
	resolver := ls.clientResolver
	local := ls.docker
	ls.mu.RUnlock()

	if resolver != nil {
		dock, err := resolver.ResolveLogClient(ctx, containerID)
		if err != nil || dock != nil {
			return dock, err
		}
	}
	if local == nil {
		return nil, fmt.Errorf("no Docker client available for container %s", containerID)
	}
	return local, nil
}

// streamLogs coalesces starts during a replay into a fresh Docker inspection.
func (ls *LogStreamer) streamLogs(ctx context.Context, stream *ContainerLogStream) {
	for {
		ls.followUntilIdle(ctx, stream)
		stream.mu.Lock()
		// A concurrent start either asks this worker to continue or sees
		// active=false and starts a new worker after we release the lock.
		continueFollowing := ctx.Err() == nil && stream.startPending
		stream.startPending = false
		stream.active = continueFollowing
		stream.mu.Unlock()
		if !continueFollowing {
			return
		}
	}
}

// followUntilIdle keeps the same buffer and subscribers through a failed follow
// request. A stopped container's finite replay ends the follow normally.
func (ls *LogStreamer) followUntilIdle(ctx context.Context, stream *ContainerLogStream) {
	const retryDelay = 2 * time.Second
	defer func() {
		if !stream.historyReady || ctx.Err() != nil {
			stream.stoppedHistory = nil
		}
	}()
	for ctx.Err() == nil {
		retry, err := ls.followLogs(ctx, stream)
		if ctx.Err() != nil {
			return
		}
		if !retry {
			if err != nil {
				stream.stoppedHistory = nil
				stream.setUnavailable(true)
			}
			return
		}
		// An ordinary stop can end the follow body cleanly. Confirm that
		// the source is unavailable before announcing a failed connection.
		if err != io.EOF && stream.setUnavailable(true) && ls.log != nil {
			ls.log.Warn("Lost Docker log stream for container %s: %v", stream.containerID, err)
		}

		timer := time.NewTimer(retryDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (ls *LogStreamer) followLogs(ctx context.Context, stream *ContainerLogStream) (bool, error) {
	dock, err := ls.clientForContainer(ctx, stream.containerID)
	if err != nil {
		return true, err
	}

	inspectResult, err := dock.ContainerInspect(ctx, stream.containerID, client.ContainerInspectOptions{})
	if err != nil {
		return !errdefs.IsNotFound(err), err
	}

	inspect := inspectResult.Container
	follow := inspect.State == nil || inspect.State.Running || inspect.State.Restarting
	tty := inspect.Config != nil && inspect.Config.Tty
	if !stream.historyReady {
		if err := ls.loadLogHistory(ctx, dock, stream, tty, follow); err != nil {
			if errors.Is(err, errDockerLogMayContinue) {
				return true, io.EOF
			}
			return !errdefs.IsNotFound(err), err
		}
		if !follow {
			return false, nil
		}
	}
	options := client.ContainerLogsOptions{
		ShowStdout: true,
		ShowStderr: true,
		Follow:     follow,
		Timestamps: true,
		Tail:       "100",
	}
	if stream.degradedTail != nil {
		return ls.followDegradedTail(ctx, dock, stream, tty, options)
	}
	boundary, remaining := stream.lastTimestamp, stream.lastTimestampCount
	reachedBoundary := boundary.IsZero()
	requestSince := boundary
	replay := stoppedDockerLogReplay{probe: stream.stoppedHistory}
	if replay.probe != nil && !boundary.IsZero() && replay.probe.first.Before(boundary) &&
		!bytes.Equal(stream.lastPartial, replay.probe.partial) {
		// See the stopped predecessor records even when the logical skip
		// cursor starts at a higher, earlier-in-source record.
		requestSince = replay.probe.first
	}
	if !requestSince.IsZero() {
		options.Since = requestSince.Format(time.RFC3339Nano)
	}
	if !boundary.IsZero() || stream.historyWasEmpty {
		options.Tail = "all"
	}
	reader, err := dock.ContainerLogs(ctx, stream.containerID, options)
	if err != nil {
		return !errdefs.IsNotFound(err), err
	}
	defer reader.Close()
	stream.setUnavailable(false)

	replayPartial := func() []byte {
		if partial := replay.partial(); len(partial) > 0 {
			return partial
		}
		if remaining == 1 && (reachedBoundary || requestSince.Equal(boundary)) {
			return stream.lastPartial
		}
		return nil
	}
	incompleteTimestamp, err := streamDockerLogRecords(reader, tty, func([]byte) bool { return !follow }, replayPartial, func(record dockerLogRecord) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		stream.historyWasEmpty = false
		timestamp := record.timestamp
		attested := len(record.partial) > 0 && bytes.Equal(record.partial, replayPartial())
		if len(record.partial) != 0 && !attested {
			if err := confirmStoppedLogTail(ctx, dock, stream.containerID); err != nil {
				if stream.lastTimestamp.IsZero() && ctx.Err() == nil {
					stream.lastTimestamp = timestamp
				}
				return err
			}
		}
		seamPassed := replay.matched
		if attested && replay.probe != nil && bytes.Equal(record.partial, replay.probe.partial) {
			// The final cursor can attest the same boundary without the earlier
			// predecessor window in this request.
			replay.matched = true
		} else {
			replay.observe(record)
		}
		if !reachedBoundary {
			if timestamp.Before(boundary) {
				return nil
			}
			reachedBoundary = true
		}
		// Moby stops applying Since at the first qualifying record. Its
		// inclusive replay can then contain older timestamps in source order.
		if remaining > 0 && !timestamp.After(boundary) {
			remaining--
			return nil
		}
		remaining = 0
		if timestamp.After(stream.lastTimestamp) {
			if seamPassed {
				stream.stoppedHistory = nil
			}
			stream.lastTimestamp = timestamp
			stream.lastTimestampCount = 0
		}
		if !stream.lastTimestamp.IsZero() {
			stream.lastTimestampCount++
			stream.lastPartial = record.partial
		}
		return ls.publishDockerRecord(ctx, stream, record)
	})
	if ctx.Err() == nil && stream.lastTimestamp.IsZero() && !incompleteTimestamp.IsZero() {
		// Anchor a first interrupted record without counting it as consumed.
		// Once a cursor exists, resume from it to cover every undelivered line.
		stream.lastTimestamp = incompleteTimestamp
	}

	if errors.Is(err, errDockerLogMayContinue) {
		return true, io.EOF
	}
	if !errors.Is(err, io.EOF) {
		return true, err
	}
	if follow {
		return true, io.EOF
	}
	return false, nil
}

const dockerHistorySize = 100

var errDockerLogMayContinue = errors.New("container logs may still have a continuation")

func confirmStoppedLogTail(ctx context.Context, dock *client.Client, containerID string) error {
	// A start may have raced the first inspect and the finite logs request.
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	inspect, err := dock.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	if err != nil {
		return err
	}
	if state := inspect.Container.State; state == nil || state.Running || state.Restarting {
		return errDockerLogMayContinue
	}
	return nil
}

type dockerLogHistory struct {
	records    [dockerHistorySize]dockerLogRecord
	seen       int
	untimed    bool
	first      time.Time
	boundary   time.Time
	incomplete time.Time
	consumed   int
	partial    []byte
	stopped    *stoppedDockerLogProbe
}

type dockerLogIdentity struct {
	timestamp time.Time
	message   [sha256.Size]byte
	oversized bool
}

func logIdentity(record dockerLogRecord) dockerLogIdentity {
	return dockerLogIdentity{record.timestamp, sha256.Sum256([]byte(record.message)), record.oversized}
}

func (identity dockerLogIdentity) matches(other dockerLogIdentity) bool {
	return identity.timestamp.Equal(other.timestamp) && identity.message == other.message && identity.oversized == other.oversized
}

// A degraded numeric tail has no source offset. Reconnect with the same bounded
// request and remember only the decoded identities we already processed.
type degradedDockerTail struct {
	records [dockerHistorySize]dockerLogIdentity
	seen    int
}

func (tail *degradedDockerTail) oldest(index int) dockerLogIdentity {
	return tail.records[(max(0, tail.seen-dockerHistorySize)+index)%dockerHistorySize]
}

func (ls *LogStreamer) followDegradedTail(ctx context.Context, dock *client.Client, stream *ContainerLogStream, tty bool, options client.ContainerLogsOptions) (bool, error) {
	reader, err := dock.ContainerLogs(ctx, stream.containerID, options)
	if err != nil {
		return !errdefs.IsNotFound(err), err
	}
	defer func() { _ = reader.Close() }()
	stream.setUnavailable(false)

	tail := stream.degradedTail
	previous := min(tail.seen, dockerHistorySize)
	// Match the incoming prefix against the previous tail's suffixes. Until
	// one is settled, keep the tentative records local to this request.
	candidates := make([]int, previous)
	for i := range candidates {
		candidates[i] = i
	}
	var pending []dockerLogRecord
	overlap := 0
	replay := stoppedDockerLogReplay{probe: stream.stoppedHistory}
	replayPartial := func() []byte {
		if partial := replay.partial(); len(partial) > 0 {
			return partial
		}
		if replay.probe == nil || replay.matched || len(pending) == 0 ||
			len(candidates) != 1 || overlap != 0 {
			return nil
		}
		// A numeric tail can displace early predecessors but still contain
		// the stopped partial. The unique matched prefix of the old suffix
		// can place it next even if the prior read continued past it.
		known := replay.probe.records[len(replay.probe.records)-1]
		if tail.oldest(candidates[0]).matches(known) {
			return replay.probe.partial
		}
		return nil
	}
	publish := func(record dockerLogRecord) error {
		if err := ls.publishDockerRecord(ctx, stream, record); err != nil {
			return err
		}
		tail.records[tail.seen%dockerHistorySize] = logIdentity(record)
		tail.seen++
		if len(record.partial) > 0 && (stream.stoppedHistory == nil || !bytes.Equal(record.partial, stream.stoppedHistory.partial)) {
			witness := &stoppedDockerLogProbe{partial: record.partial, records: make([]dockerLogIdentity, min(tail.seen, dockerHistorySize))}
			for i := range witness.records {
				witness.records[i] = tail.oldest(i)
			}
			stream.stoppedHistory = witness
		}
		return nil
	}
	acceptPartial := func(line []byte) bool { return !options.Follow || bytes.Equal(line, replayPartial()) }
	_, err = streamDockerLogRecords(reader, tty, acceptPartial, replayPartial, func(record dockerLogRecord) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(record.partial) > 0 && bytes.Equal(record.partial, replayPartial()) {
			replay.matched = true
		} else if len(record.partial) > 0 {
			if err := confirmStoppedLogTail(ctx, dock, stream.containerID); err != nil {
				return err
			}
		}
		replay.observe(record)
		if len(candidates) == 0 {
			return publish(record)
		}
		pending = append(pending, record)
		identity := logIdentity(record)
		next := candidates[:0]
		for _, at := range candidates {
			if !identity.matches(tail.oldest(at)) {
				continue
			}
			if at+1 == previous {
				overlap = len(pending)
			} else {
				next = append(next, at+1)
			}
		}
		candidates = next
		if len(candidates) == 0 {
			for _, fresh := range pending[overlap:] {
				if err := publish(fresh); err != nil {
					return err
				}
			}
			pending = nil
		}
		return nil
	})
	if errors.Is(err, errDockerLogMayContinue) {
		return true, io.EOF
	}
	if errors.Is(err, io.EOF) && !options.Follow {
		return false, nil
	}
	return true, err
}

// A pending probe keeps one raw partial and fingerprints of its retained
// predecessors, rather than pinning the whole log tail throughout an outage.
type stoppedDockerLogProbe struct {
	first   time.Time
	seen    int
	partial []byte
	records []dockerLogIdentity
}

func (history *dockerLogHistory) stoppedProbe() *stoppedDockerLogProbe {
	if len(history.partial) == 0 {
		return nil
	}
	records := make([]dockerLogIdentity, min(history.seen, dockerHistorySize))
	for i := range records {
		records[i] = logIdentity(history.records[(history.seen-len(records)+i)%dockerHistorySize])
	}
	return &stoppedDockerLogProbe{first: history.first, seen: history.seen, partial: history.partial, records: records}
}

// A read can see a known seam again on each inclusive replay. Observation is
// local to that read, while the original witness is immutable.
type stoppedDockerLogReplay struct {
	probe    *stoppedDockerLogProbe
	observed [dockerHistorySize]dockerLogIdentity
	seen     int
	matched  bool
}

func (replay *stoppedDockerLogReplay) partial() []byte {
	if replay.probe == nil || replay.matched {
		return nil
	}
	preceding := len(replay.probe.records) - 1
	if replay.seen < preceding {
		return nil
	}
	for i := range preceding {
		if !replay.observed[(replay.seen-1-i)%dockerHistorySize].matches(replay.probe.records[preceding-1-i]) {
			return nil
		}
	}
	return replay.probe.partial
}

func (replay *stoppedDockerLogReplay) observe(record dockerLogRecord) {
	if replay.probe == nil || replay.matched {
		return
	}
	identity := logIdentity(record)
	replay.matched = bytes.Equal(record.partial, replay.partial()) && len(record.partial) > 0 &&
		identity.matches(replay.probe.records[len(replay.probe.records)-1])
	replay.observed[replay.seen%dockerHistorySize] = identity
	replay.seen++
}

func readDockerLogHistory(ctx context.Context, dock *client.Client, containerID string, tty, running bool, since time.Time, stoppedProbe *stoppedDockerLogProbe) (*dockerLogHistory, error) {
	options := client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true, Timestamps: true, Tail: "100"}
	if !since.IsZero() {
		options.Since = since.Format(time.RFC3339Nano)
		options.Tail = "all"
	}
	reader, err := dock.ContainerLogs(ctx, containerID, options)
	if err != nil {
		return nil, err
	}
	defer func() { _ = reader.Close() }()
	history := dockerLogHistory{stopped: stoppedProbe}
	replay := stoppedDockerLogReplay{probe: stoppedProbe}
	// The Docker request is finite, but a running producer can still append
	// fragments after EOF. Only the previously attested bytes are already
	// complete if the producer has since restarted.
	acceptPartial := func(line []byte) bool { return !running || bytes.Equal(line, replay.partial()) }
	incomplete, err := streamDockerLogRecords(reader, tty, acceptPartial, replay.partial, func(record dockerLogRecord) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(record.partial) != 0 && !bytes.Equal(record.partial, replay.partial()) {
			if err := confirmStoppedLogTail(ctx, dock, containerID); err != nil {
				history.incomplete = record.timestamp
				return err
			}
		}
		seamPassed := replay.matched
		replay.observe(record)
		history.records[history.seen%dockerHistorySize] = record
		history.seen++
		if record.timestamp.IsZero() {
			history.untimed = true
			return nil
		}
		if history.first.IsZero() {
			history.first = record.timestamp
		}
		if record.timestamp.After(history.boundary) {
			if seamPassed {
				history.stopped = nil
			}
			history.boundary = record.timestamp
			history.consumed = 0
		}
		if !history.boundary.IsZero() {
			history.consumed++
			history.partial = record.partial
		}
		return nil
	})
	if history.incomplete.IsZero() {
		history.incomplete = incomplete
	}
	if !errors.Is(err, io.EOF) {
		return &history, err
	}
	if err := ctx.Err(); err != nil {
		return &history, err
	}
	if !replay.matched {
		history.stopped = nil
	}
	return &history, nil
}

// loadLogHistory uses the numeric tail as a timestamp hint. An older record in
// source order may have a higher timestamp and open the inclusive Since gate
// ahead of that tail. Measure the offset on a finite Since snapshot before
// publishing its last 100 records or beginning the live follow.
func (ls *LogStreamer) loadLogHistory(ctx context.Context, dock *client.Client, stream *ContainerLogStream, tty, follow bool) error {
	historyCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	stoppedProbe := stream.stoppedHistory
	var history *dockerLogHistory
	var resume time.Time
	var probeCount int
	var err error
	if stoppedProbe != nil {
		resume, probeCount = stoppedProbe.first, stoppedProbe.seen
	} else {
		history, err = readDockerLogHistory(historyCtx, dock, stream.containerID, tty, follow, time.Time{}, nil)
		if history != nil {
			resume = history.first
			if resume.IsZero() {
				resume = history.incomplete
			}
		}
		if err == nil && !history.untimed && !history.first.IsZero() {
			probeCount, stoppedProbe = history.seen, history.stoppedProbe()
		}
	}
	calibrationFailed := false
	if probeCount > 0 {
		history, err = readDockerLogHistory(historyCtx, dock, stream.containerID, tty, follow, resume, stoppedProbe)
		calibrationFailed = err != nil
		if err == nil && history.seen < probeCount {
			err = errors.New("log history changed during the initial Docker replay")
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			stream.stoppedHistory = nil
			return err
		}
		stream.historyFailures++
		if (calibrationFailed && stoppedProbe != nil || resume.IsZero()) &&
			(errors.Is(historyCtx.Err(), context.DeadlineExceeded) || stream.historyFailures >= 3) {
			// A slow or repeatedly failed snapshot must not prevent ordinary
			// delivery. No history was published, so start with the bounded
			// numeric tail and reuse the witness only if its overlap remains.
			stream.stoppedHistory = stoppedProbe
			stream.degradedTail = &degradedDockerTail{}
			stream.historyReady = true
		} else if calibrationFailed && stoppedProbe != nil {
			// A failed response cannot publish or consume the witness.
			stream.stoppedHistory = stoppedProbe
		} else {
			stream.stoppedHistory = nil
			// No snapshot has been published. Resume from the earliest known
			// timestamp without claiming any records from the cut response.
			if !resume.IsZero() {
				stream.lastTimestamp = resume
				stream.historyReady = true
			}
		}
		return err
	}
	stream.historyFailures = 0
	stream.stoppedHistory = nil
	if history.untimed && follow {
		// Without usable timestamps, let the original Tail=100 live request
		// supply history once instead of publishing an unseekable snapshot.
		stream.historyReady = true
		return nil
	}
	if !follow {
		stream.setUnavailable(false)
	}
	for i := max(0, history.seen-dockerHistorySize); i < history.seen; i++ {
		if err := ls.publishDockerRecord(ctx, stream, history.records[i%dockerHistorySize]); err != nil {
			return err
		}
	}
	stream.historyReady = true
	stream.historyWasEmpty = history.seen == 0
	if !history.untimed {
		stream.stoppedHistory = history.stopped
		stream.lastTimestamp = history.boundary
		stream.lastTimestampCount = history.consumed
		stream.lastPartial = history.partial
		if stream.lastTimestamp.IsZero() {
			stream.lastTimestamp = history.incomplete
		}
	}
	return nil
}

func streamDockerLogRecords(reader io.Reader, tty bool, acceptPartialAtEOF func([]byte) bool, replayPartial func() []byte, record func(dockerLogRecord) error) (time.Time, error) {
	if tty {
		return readDockerLogRecords(reader, acceptPartialAtEOF, replayPartial, record)
	}
	pr, pw := io.Pipe()
	defer func() { _ = pr.Close() }()
	go func() {
		_, err := CopyDockerLogs(pw, pw, reader)
		_ = pw.CloseWithError(err)
	}()
	return readDockerLogRecords(pr, acceptPartialAtEOF, replayPartial, record)
}

func (ls *LogStreamer) publishDockerRecord(ctx context.Context, stream *ContainerLogStream, record dockerLogRecord) error {
	if record.oversized {
		return nil
	}
	// Keep the last overwrite in progress lines with carriage returns.
	line := strings.TrimSuffix(record.message, "\r")
	line = line[strings.LastIndexByte(line, '\r')+1:]
	if line == "" || ls.shouldFilterLine(line) {
		return nil
	}
	timestamp := record.timestamp
	if timestamp.IsZero() {
		timestamp = time.Now()
	}
	entry := &v1.LogEntry{
		Timestamp: timestamppb.New(timestamp),
		Message:   line,
		Level:     "info",
		Source:    "stdout",
	}
	ls.mu.RLock()
	defer ls.mu.RUnlock()
	stream.mu.Lock()
	defer stream.mu.Unlock()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	ls.publishLocked(stream, entry)
	return nil
}

// shouldFilterLine checks if a log line should be filtered
func (ls *LogStreamer) shouldFilterLine(line string) bool {
	// Filter out RCON connection spam
	filters := []string{
		"Thread RCON Client",
		"[RCON Listener",
		"Rcon connection from",
	}

	for _, filter := range filters {
		if strings.Contains(line, filter) {
			return true
		}
	}

	return false
}

// AddCommandEntry prepends command execution with command input log
func (ls *LogStreamer) AddCommandEntry(containerID, command string, timestamp time.Time) {
	ls.mu.Lock()
	defer ls.mu.Unlock()

	stream := ls.streams[containerID]
	if stream == nil {
		// Create a new stream if it doesn't exist
		stream = &ContainerLogStream{
			containerID: containerID,
			logs:        make([]*v1.LogEntry, 0, ls.maxEntries),
			maxEntries:  ls.maxEntries,
			active:      false,
		}
		ls.streams[containerID] = stream
	}

	stream.mu.Lock()
	defer stream.mu.Unlock()

	// Add command entry with the provided timestamp + ANSI to prevent color bleed
	entry := &v1.LogEntry{
		Timestamp: timestamppb.New(timestamp),
		Message:   "\u001b[0m" + command,
		Level:     "debug",
		Source:    "command",
		IsCommand: true,
		IsError:   false,
	}

	ls.publishLocked(stream, entry)
}

// AddCommandOutput adds command output to the log stream (after execution)
func (ls *LogStreamer) AddCommandOutput(containerID, output string, success bool, timestamp time.Time) {
	ls.mu.RLock()
	defer ls.mu.RUnlock()
	stream, exists := ls.streams[containerID]

	if !exists {
		return // No stream to add to
	}

	stream.mu.Lock()
	defer stream.mu.Unlock()

	// Add output entry if present + ANSI to prevent color bleed
	if output != "" {
		output = "\u001b[0m" + output + "\u001b[0m"
		lines := strings.Split(strings.TrimSpace(output), "\n")
		for _, line := range lines {
			if line != "" {
				entry := &v1.LogEntry{
					Timestamp: timestamppb.New(timestamp),
					Message:   line,
					Level:     "debug",
					Source:    "command_output",
					IsCommand: false,
					IsError:   !success,
				}
				ls.publishLocked(stream, entry)
			}
		}
	} else if !success {
		// Add error message if command failed with no output
		entry := &v1.LogEntry{
			Timestamp: timestamppb.New(timestamp),
			Message:   "Command failed to execute",
			Level:     "error",
			Source:    "command_output",
			IsCommand: false,
			IsError:   true,
		}
		ls.publishLocked(stream, entry)
	}
}

// GetLogs gets logs for a container
func (ls *LogStreamer) GetLogs(containerID string, tail int) []*v1.LogEntry {
	ls.mu.RLock()
	stream, exists := ls.streams[containerID]
	ls.mu.RUnlock()

	if !exists {
		return []*v1.LogEntry{}
	}

	stream.mu.RLock()
	defer stream.mu.RUnlock()
	return stream.snapshotLocked(tail)
}

func (stream *ContainerLogStream) snapshotLocked(tail int) []*v1.LogEntry {
	if tail <= 0 || tail > len(stream.logs) {
		tail = len(stream.logs)
	}
	result := make([]*v1.LogEntry, tail)
	copy(result, stream.logs[len(stream.logs)-tail:])
	return result
}

// ResyncSubscriber returns the retained tail and discards queued copies for
// the single reader of ch. The exact owner must still match, independent of
// aliases used for cleanup. Publishers hold the same lock order across the
// buffer append and broadcast, so subsequent entries can only enter the queue
// after the snapshot cut.
func (ls *LogStreamer) ResyncSubscriber(containerID string, ch chan *v1.LogEntry, tail int) ([]*v1.LogEntry, bool) {
	ls.mu.RLock()
	defer ls.mu.RUnlock()
	stream := ls.streams[containerID]
	if stream == nil {
		return nil, false
	}
	stream.mu.RLock()
	defer stream.mu.RUnlock()
	ls.subMu.RLock()
	defer ls.subMu.RUnlock()
	if !ls.subscribers[containerID][ch] {
		return nil, false
	}
	for range len(ch) {
		<-ch
	}
	select {
	case <-ls.overflows[ch]:
	default:
	}
	return stream.snapshotLocked(tail), true
}

// ClearLogs clears logs for a container
func (ls *LogStreamer) ClearLogs(containerID string) {
	ls.mu.RLock()
	stream, exists := ls.streams[containerID]
	ls.mu.RUnlock()

	if exists {
		stream.mu.Lock()
		stream.logs = nil
		stream.mu.Unlock()
	}
}

// Subscribe creates a channel that receives new log entries for a container
func (ls *LogStreamer) Subscribe(containerID string) chan *v1.LogEntry {
	ch, _ := ls.subscribe(containerID, nil)
	return ch
}

// SubscribeWithOverflow signals when a full subscriber queue omits an entry.
// It returns the channel's owner after resolving any completed migrations.
// Both channels close when the subscription is removed.
func (ls *LogStreamer) SubscribeWithOverflow(containerID string) (chan *v1.LogEntry, <-chan struct{}, string) {
	overflow := make(chan struct{}, 1)
	ch, owner := ls.subscribe(containerID, overflow)
	return ch, overflow, owner
}

func (ls *LogStreamer) subscribe(containerID string, overflow chan struct{}) (chan *v1.LogEntry, string) {
	ls.subMu.Lock()
	defer ls.subMu.Unlock()

	containerID = ls.resolveContainerIDLocked(containerID)
	ch := make(chan *v1.LogEntry, 100) // Buffered channel

	if ls.subscribers[containerID] == nil {
		ls.subscribers[containerID] = make(map[chan *v1.LogEntry]bool)
	}
	ls.subscribers[containerID][ch] = true
	if overflow != nil {
		ls.overflows[ch] = overflow
	}

	return ch, containerID
}

// Unsubscribe removes a subscriber channel for a container.
//
// The containerID may be one the channel was originally registered under and
// has since been migrated away from (see MigrateSubscribers); the alias chain
// is followed so the channel is found and closed rather than silently leaked.
func (ls *LogStreamer) Unsubscribe(containerID string, ch chan *v1.LogEntry) {
	ls.subMu.Lock()
	defer ls.subMu.Unlock()

	target := ls.resolveContainerIDLocked(containerID)
	if subs, ok := ls.subscribers[target]; ok {
		if subs[ch] {
			delete(subs, ch)
			ls.closeSubscriberLocked(ch)
		}
		if len(subs) == 0 {
			delete(ls.subscribers, target)
		}
	}
}

func (ls *LogStreamer) closeSubscriberLocked(ch chan *v1.LogEntry) {
	if overflow := ls.overflows[ch]; overflow != nil {
		delete(ls.overflows, ch)
		close(overflow)
	}
	close(ch)
}

// resolveContainerIDLocked follows the alias chain recorded by
// MigrateSubscribers so an unsubscribe issued against a container's previous ID
// still reaches the set its subscribers were moved to. The hop bound guards
// against a malformed cycle. Callers must hold subMu.
func (ls *LogStreamer) resolveContainerIDLocked(containerID string) string {
	const maxHops = 16
	for hops := 0; hops < maxHops; hops++ {
		next, ok := ls.containerAliases[containerID]
		if !ok || next == "" || next == containerID {
			break
		}
		containerID = next
	}
	return containerID
}

// Move all subscribers from old container to new container, recording an alias
// so a later Unsubscribe against oldContainerID still resolves correctly.
func (ls *LogStreamer) MigrateSubscribers(oldContainerID, newContainerID string) {
	ls.subMu.Lock()
	defer ls.subMu.Unlock()

	if oldContainerID == "" || newContainerID == "" || oldContainerID == newContainerID {
		return
	}

	// Record the alias first: the channel was registered under the old ID, so
	// even if there is nothing to move right now, an unsubscribe against the
	// old ID must still dereference to the new container's channel set.
	ls.containerAliases[oldContainerID] = newContainerID

	if ls.subscribers[newContainerID] == nil && len(ls.subscribers[oldContainerID]) > 0 {
		ls.subscribers[newContainerID] = make(map[chan *v1.LogEntry]bool)
	}

	for ch := range ls.subscribers[oldContainerID] {
		ls.subscribers[newContainerID][ch] = true
	}
	delete(ls.subscribers, oldContainerID)
}

// publishLocked retains and delivers each entry in one cut with resync.
// The caller holds ls.mu and the stream's write lock.
func (ls *LogStreamer) publishLocked(stream *ContainerLogStream, entry *v1.LogEntry) {
	// Docker and command output may contain arbitrary bytes. Normalize only
	// the display text so one line cannot invalidate the protobuf snapshot.
	entry.Message = strings.ToValidUTF8(entry.Message, "\uFFFD")
	stream.logs = append(stream.logs, entry)
	if len(stream.logs) > stream.maxEntries {
		stream.logs = stream.logs[len(stream.logs)-stream.maxEntries:]
	}
	ls.broadcast(stream.containerID, entry)
}

func (ls *LogStreamer) broadcast(containerID string, entry *v1.LogEntry) {
	ls.subMu.RLock()
	defer ls.subMu.RUnlock()
	for ch := range ls.subscribers[containerID] {
		select {
		case ch <- entry:
		default:
			select {
			case ls.overflows[ch] <- struct{}{}:
			default:
			}
		}
	}
}
