// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package worldview

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	blueMapStreamLifetime   = 12 * time.Second
	blueMapEventBufferBytes = 4096
	blueMapTileDataBytes    = 256
	blueMapMarkerDataBytes  = 256 << 10
	blueMapMarkerRetry      = "retry: 15000\n\n"
)

var errBlueMapMarkerTooLarge = errors.New("BlueMap marker snapshot exceeds the stream limit")

type blueMapLiveRoute uint8

const (
	blueMapAsset blueMapLiveRoute = iota
	blueMapTileEvents
	blueMapPlayerData
)

func classifyBlueMapLiveRoute(asset string) blueMapLiveRoute {
	relativeAsset := "/" + asset
	if strings.HasSuffix(relativeAsset, "/live/players.json") ||
		strings.HasSuffix(relativeAsset, "/assets/playerheads") ||
		strings.Contains(relativeAsset, "/assets/playerheads/") {
		return blueMapPlayerData
	}
	mapRoute, ok := strings.CutPrefix(asset, "maps/")
	if !ok {
		return blueMapAsset
	}
	_, relative, ok := strings.Cut(mapRoute, "/")
	if !ok {
		return blueMapAsset
	}
	if relative == "live/sse" {
		return blueMapTileEvents
	}
	return blueMapAsset
}

func isEventStream(contentType string) bool {
	mediaType, _, _ := strings.Cut(contentType, ";")
	return strings.EqualFold(strings.TrimSpace(mediaType), "text/event-stream")
}

func (h *proxyHandler) proxyManagedBlueMapEvents(w http.ResponseWriter, r *http.Request, baseURL, asset string, started, expires time.Time) {
	if r.Header.Get("Range") != "" {
		http.Error(w, "range unsupported for tile events", http.StatusBadRequest)
		return
	}
	deadline := started.Add(blueMapStreamLifetime)
	if expires.Before(deadline) {
		deadline = expires
	}
	ctx, cancel := context.WithDeadline(r.Context(), deadline)
	defer cancel()
	upstream, err := h.upstreamRequest(r.WithContext(ctx), baseURL, asset)
	if err != nil {
		http.Error(w, "invalid renderer asset path", http.StatusForbidden)
		return
	}
	upstream.Header.Set("Accept", "text/event-stream")
	upstream.Header.Set("Accept-Encoding", "identity")
	resp, err := h.deps.Client.Do(upstream)
	if err != nil {
		http.Error(w, "tile events unavailable", http.StatusBadGateway)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		http.NotFound(w, r)
		return
	}
	encoding := resp.Header.Get("Content-Encoding")
	if resp.StatusCode != http.StatusOK || !isEventStream(resp.Header.Get("Content-Type")) ||
		(encoding != "" && !strings.EqualFold(encoding, "identity")) {
		http.Error(w, "tile events unavailable", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method == http.MethodHead {
		return
	}
	controller := http.NewResponseController(w)
	// Preserve a shorter listener timeout. Anchor our cap at handler entry so
	// time spent resolving/authenticating the renderer cannot extend it.
	if timeout := h.deps.ServerWriteTimeout; timeout <= 0 || deadline.Before(started.Add(timeout)) {
		if err := controller.SetWriteDeadline(deadline); err != nil {
			w.Header().Del("Content-Type")
			http.Error(w, "tile streaming unavailable", http.StatusServiceUnavailable)
			return
		}
	}
	if err := controller.Flush(); err != nil {
		return
	}
	forwardBlueMapEvents(ctx, w, controller, resp.Body)
}

type blueMapEventKind uint8

const (
	blueMapNoEvent blueMapEventKind = iota
	blueMapTile
	blueMapMarkers
)

// Player events and upstream control fields never cross the stream. Marker
// snapshots come from the same attested CLI supplier as the scoped marker GET.
type blueMapEventFrame struct {
	kind blueMapEventKind
	data []byte
	bad  bool
}

func (frame *blueMapEventFrame) readLine(line []byte) {
	field, value, ok := bytes.Cut(line, []byte(":"))
	if !ok {
		frame.bad = true
		return
	}
	value = bytes.TrimPrefix(value, []byte(" "))
	switch string(field) {
	case "":
		// Comment or keepalive.
	case "event":
		if frame.kind != blueMapNoEvent {
			frame.bad = true
			return
		}
		switch string(value) {
		case "tile":
			frame.kind = blueMapTile
		case "marker":
			frame.kind = blueMapMarkers
		default:
			frame.bad = true
		}
	case "data":
		if frame.kind == blueMapNoEvent || frame.data != nil || len(value) == 0 ||
			(frame.kind == blueMapTile && len(value) > blueMapTileDataBytes) {
			frame.bad = true
			return
		}
		frame.data = bytes.Clone(value)
	default:
		frame.bad = true
	}
}

func readBlueMapEventLine(reader *bufio.Reader, marker bool) ([]byte, bool, error) {
	line, err := reader.ReadSlice('\n')
	if !errors.Is(err, bufio.ErrBufferFull) {
		return line, false, err
	}
	if !marker || !bytes.HasPrefix(line, []byte("data:")) {
		// Discard an oversize unknown/player/tile line without buffering its
		// contents or interpreting it as an unsupported marker snapshot.
		for errors.Is(err, bufio.ErrBufferFull) {
			_, err = reader.ReadSlice('\n')
		}
		return nil, true, err
	}
	buffer := bytes.Clone(line)
	for errors.Is(err, bufio.ErrBufferFull) {
		line, err = reader.ReadSlice('\n')
		if len(buffer)+len(line) > blueMapMarkerDataBytes {
			return nil, false, errBlueMapMarkerTooLarge
		}
		buffer = append(buffer, line...)
	}
	return buffer, false, err
}

func forwardBlueMapEvents(ctx context.Context, dst io.Writer, response *http.ResponseController, body io.Reader) {
	reader := bufio.NewReaderSize(io.LimitReader(body, MaxAssetBytes), blueMapEventBufferBytes)
	frame := blueMapEventFrame{}
	for ctx.Err() == nil {
		line, skipped, err := readBlueMapEventLine(reader, frame.kind == blueMapMarkers && !frame.bad)
		if err != nil {
			if ctx.Err() == nil && frame.kind == blueMapMarkers {
				retryBlueMapMarkerPolling(dst, response)
			}
			return
		}
		if skipped {
			frame.bad = true
			continue
		}
		line = bytes.TrimSuffix(bytes.TrimSuffix(line, []byte("\n")), []byte("\r"))
		if len(line) != 0 {
			if !frame.bad {
				frame.readLine(line)
			}
			continue
		}
		if frame.kind == blueMapMarkers && frame.bad {
			retryBlueMapMarkerPolling(dst, response)
			return
		}
		if !frame.bad {
			var name string
			var payload []byte
			switch frame.kind {
			case blueMapTile:
				if tile, ok := parseBlueMapTile(frame.data); ok {
					name = "tile"
					payload = fmt.Appendf(nil, "{\"x\":%d,\"y\":%d,\"lod\":%d}", tile["x"], tile["y"], tile["lod"])
				}
			case blueMapMarkers:
				payload = canonicalBlueMapMarkers(frame.data)
				if len(payload) == 0 {
					retryBlueMapMarkerPolling(dst, response)
					return
				}
				name = "marker"
			}
			if len(payload) > blueMapMarkerDataBytes {
				retryBlueMapMarkerPolling(dst, response)
				return
			}
			if len(payload) > 0 {
				if _, err := fmt.Fprintf(dst, "event: %s\ndata: %s\n\n", name, payload); err != nil || response.Flush() != nil {
					return
				}
			}
		}
		frame = blueMapEventFrame{}
	}
}

func retryBlueMapMarkerPolling(dst io.Writer, response *http.ResponseController) {
	// Leave time after EOF for the app's ten-second ordinary marker poll.
	// This reconnect interval is Panel-owned.
	if _, err := io.WriteString(dst, blueMapMarkerRetry); err == nil {
		_ = response.Flush()
	}
}

// The API pinned by v5.29 supplies a map of MarkerSet values. Keep the
// fields of its five supported marker types intact for the existing viewer.
type blueMapMarkerSet struct {
	Label         string                     `json:"label,omitempty"`
	Toggleable    bool                       `json:"toggleable"`
	DefaultHidden bool                       `json:"defaultHidden"`
	Sorting       int32                      `json:"sorting"`
	Markers       map[string]json.RawMessage `json:"markers"`
}

func canonicalBlueMapMarkers(data []byte) []byte {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var sets map[string]*blueMapMarkerSet
	if decoder.Decode(&sets) != nil || sets == nil {
		return nil
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil
	}
	for _, set := range sets {
		if set == nil || set.Markers == nil {
			return nil
		}
		for _, raw := range set.Markers {
			var marker struct{ Type string }
			if json.Unmarshal(raw, &marker) != nil {
				return nil
			}
			switch marker.Type {
			case "shape", "extrude", "line", "html", "poi":
			default:
				return nil
			}
		}
	}
	canonical, err := json.Marshal(sets)
	if err != nil {
		return nil
	}
	return canonical
}

func parseBlueMapTile(data []byte) (map[string]int32, bool) {
	// The pinned Java renderer sends one JSON object with these three int
	// fields. Reject duplicate, missing, null and out-of-range fields.
	decoder := json.NewDecoder(bytes.NewReader(data))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return nil, false
	}
	tile := make(map[string]int32, 3)
	for decoder.More() {
		token, err := decoder.Token()
		key, ok := token.(string)
		if err != nil || !ok || (key != "x" && key != "y" && key != "lod") {
			return nil, false
		}
		if _, duplicate := tile[key]; duplicate {
			return nil, false
		}
		var value *int32
		if err := decoder.Decode(&value); err != nil || value == nil {
			return nil, false
		}
		tile[key] = *value
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('}') {
		return nil, false
	}
	_, err := decoder.Token()
	return tile, err == io.EOF && len(tile) == 3 && tile["lod"] >= 0
}
