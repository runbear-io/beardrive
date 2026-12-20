package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/runbear-io/beardrive/internal/config"
	"github.com/runbear-io/beardrive/internal/journal"
	"github.com/runbear-io/beardrive/internal/remote"
	"github.com/runbear-io/beardrive/internal/store"
)

type desktopOpKey struct {
	device string
	seq    int64
}

type desktopHistoryDevice struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
	OS   string `json:"os,omitempty"`
}

type desktopHistoryEntry struct {
	Time     string               `json:"time"`
	OpTime   string               `json:"op_time,omitempty"`
	Mtime    string               `json:"mtime,omitempty"`
	Kind     string               `json:"kind"`
	Path     string               `json:"path"`
	PathRaw  string               `json:"path_raw,omitempty"`
	Size     int64                `json:"size,omitempty"`
	Blob     string               `json:"blob,omitempty"`
	Prev     string               `json:"prev,omitempty"`
	User     string               `json:"user,omitempty"`
	UserName string               `json:"user_name,omitempty"`
	Author   string               `json:"author,omitempty"`
	Device   desktopHistoryDevice `json:"device"`
	Note     string               `json:"note,omitempty"`
	Session  string               `json:"session,omitempty"`
	Seq      int64                `json:"seq,omitempty"`
	Lamport  int64                `json:"lamport,omitempty"`
	Live     bool                 `json:"live"`
}

type desktopHistorySegment struct {
	Path    string `json:"path"`
	PathRaw string `json:"path_raw,omitempty"`
	From    string `json:"from,omitempty"`
	To      string `json:"to,omitempty"`
}

type desktopMoveSegment struct {
	Path string
	From time.Time
	To   time.Time
}

func parseDesktopHistorySegments(raw *[]desktopHistorySegment) ([]desktopMoveSegment, bool, bool) {
	if raw == nil {
		return nil, false, true
	}
	out := make([]desktopMoveSegment, 0, len(*raw))
	for _, s := range *raw {
		seg := desktopMoveSegment{Path: journal.ResolvePathRaw(s.Path, s.PathRaw)}
		if s.From != "" {
			t, err := time.Parse(time.RFC3339Nano, s.From)
			if err != nil {
				return nil, true, false
			}
			seg.From = t
		}
		if s.To != "" {
			t, err := time.Parse(time.RFC3339Nano, s.To)
			if err != nil {
				return nil, true, false
			}
			seg.To = t
		}
		out = append(out, seg)
	}
	return out, true, true
}

func inDesktopSegments(segs []desktopMoveSegment, p string, at time.Time) bool {
	for _, s := range segs {
		switch {
		case s.Path != p:
		case !s.From.IsZero() && at.Before(s.From):
		case !s.To.IsZero() && !at.Before(s.To):
		default:
			return true
		}
	}
	return false
}

type desktopHistoryResponse struct {
	Entries     []desktopHistoryEntry    `json:"entries"`
	CurrentBlob *string                  `json:"current_blob,omitempty"`
	NextCursor  string                   `json:"next_cursor,omitempty"`
	Segments    *[]desktopHistorySegment `json:"segments,omitempty"`
}

type desktopHistDay struct {
	Date  string `json:"date"`
	Agent int    `json:"agent"`
	Human int    `json:"human"`
}

type desktopHistorySummary struct {
	Total   int              `json:"total"`
	Agent   int              `json:"agent"`
	Human   int              `json:"human"`
	Devices int              `json:"devices"`
	Days    []desktopHistDay `json:"days"`
}

type desktopHistoryEmptied struct {
	Paths []string `json:"paths"`
}

func shouldFallbackToLocal(status int) bool {
	switch status {
	case http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout,
		http.StatusInternalServerError,
		http.StatusNotFound:
		return true
	}
	return false
}

func writeBuffered(w http.ResponseWriter, buf *bufferedResponseWriter, body []byte, dropContentLength bool) {
	for k, vals := range buf.header {
		if dropContentLength && strings.EqualFold(k, "Content-Length") {
			continue
		}
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	status := buf.status
	if status == 0 {
		status = http.StatusOK
	}
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func unpushedLocalState(vb *volumesBackend, hubID string) (*store.Store, []journal.Op, bool) {
	if vb == nil {
		return nil, nil, false
	}
	st, err := vb.store(hubID)
	if err != nil {
		return nil, nil, false
	}
	ops, err := st.UnpushedLocalOps()
	if err != nil || len(ops) == 0 {
		return st, nil, false
	}
	return st, ops, true
}

func fetchHubProjectJSONWithHeader(ctx context.Context, hubID, pathAndQuery string, dst any) (http.Header, bool) {
	m, ok := desktopMounts()[hubID]
	if !ok || strings.TrimSpace(m.server) == "" {
		return nil, false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	u := strings.TrimRight(m.server, "/") + "/api/p/" + url.PathEscape(hubID) + pathAndQuery
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, false
	}
	settings, _ := config.LoadSettings()
	token := os.Getenv("BDRIVE_TOKEN")
	if token == "" {
		token = settings.Token
	}
	if token != "" && tokenGoesTo(m.server) {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	remote.ApplyClientVersionHeaders(req)

	resp, err := initClient.Do(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, false
	}
	if json.Unmarshal(body, dst) != nil {
		return nil, false
	}
	return resp.Header, true
}

func fetchHubProjectJSON(ctx context.Context, hubID, pathAndQuery string, dst any) bool {
	_, ok := fetchHubProjectJSONWithHeader(ctx, hubID, pathAndQuery, dst)
	return ok
}

func historyHasCausalMetadata(hdr http.Header, entries []desktopHistoryEntry) bool {
	if hdr != nil && hdr.Get("X-Bdrive-History-Order") == "causal" {
		return true
	}
	if len(entries) == 0 {
		return false
	}
	for _, e := range entries {
		if e.Lamport <= 0 || e.OpTime == "" {
			return false
		}
		if _, err := time.Parse(time.RFC3339Nano, e.OpTime); err != nil {
			return false
		}
	}
	return true
}

// dedupUnpushedWithHub filters out ops that were already pushed to the hub
// during an in-flight push race before local sync_state updated PushedSeq.
func dedupUnpushedWithHub(ctx context.Context, hubID string, unpushed []journal.Op) []journal.Op {
	if len(unpushed) == 0 {
		return nil
	}
	byDev := make(map[string]struct{})
	for _, op := range unpushed {
		byDev[op.Device] = struct{}{}
	}
	hubSeen := make(map[desktopOpKey]bool)
	hubMaxSeq := make(map[string]int64, len(byDev))
	for dev := range byDev {
		var resp desktopHistoryResponse
		if !fetchHubProjectJSON(ctx, hubID, "/history?device="+url.QueryEscape(dev)+"&n=100", &resp) {
			continue
		}
		var maxS int64
		for _, e := range resp.Entries {
			if e.Seq > 0 {
				hubSeen[desktopOpKey{device: e.Device.ID, seq: e.Seq}] = true
				if e.Seq > maxS {
					maxS = e.Seq
				}
			}
		}
		hubMaxSeq[dev] = maxS
	}
	out := make([]journal.Op, 0, len(unpushed))
	for _, op := range unpushed {
		if hubSeen[desktopOpKey{device: op.Device, seq: op.Seq}] {
			continue
		}
		if maxS := hubMaxSeq[op.Device]; maxS > 0 && op.Seq <= maxS {
			continue
		}
		out = append(out, op)
	}
	return out
}

func histEntryTime(e desktopHistoryEntry) time.Time {
	if e.OpTime != "" {
		if ts, err := time.Parse(time.RFC3339Nano, e.OpTime); err == nil {
			return ts.UTC()
		}
	}
	if ts, err := time.Parse(time.RFC3339, e.Time); err == nil {
		return ts.UTC()
	}
	return time.Time{}
}

// histEntryCompare mirrors webapp histLess: newest OpTime first, breaking ties
// by reverse journal.Less (Lamport, Device.ID, Seq descending).
func histEntryCompare(a, b desktopHistoryEntry) int {
	ta, tb := histEntryTime(a), histEntryTime(b)
	if !ta.Equal(tb) {
		if ta.After(tb) {
			return -1
		}
		return 1
	}
	if a.Lamport != b.Lamport {
		if a.Lamport > b.Lamport {
			return -1
		}
		return 1
	}
	if a.Device.ID != b.Device.ID {
		if a.Device.ID > b.Device.ID {
			return -1
		}
		return 1
	}
	if a.Seq != b.Seq {
		if a.Seq > b.Seq {
			return -1
		}
		return 1
	}
	return 0
}

func encodeHistEntryCursor(e desktopHistoryEntry) string {
	t := e.OpTime
	if t == "" {
		t = e.Time
	}
	raw, err := json.Marshal(struct {
		T string `json:"t"`
		L int64  `json:"l"`
		S int64  `json:"s"`
		D string `json:"d"`
	}{
		T: t,
		L: e.Lamport,
		S: e.Seq,
		D: e.Device.ID,
	})
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

func historyEntryToOp(e desktopHistoryEntry) journal.Op {
	kind := journal.KindPut
	if e.Kind == "delete" {
		kind = journal.KindDelete
	}
	return journal.Op{
		Seq:     e.Seq,
		Lamport: e.Lamport,
		Time:    histEntryTime(e),
		Device:  e.Device.ID,
		Kind:    kind,
		Path:    journal.ResolvePathRaw(e.Path, e.PathRaw),
		Blob:    e.Blob,
		Size:    e.Size,
	}
}

func hubHistoryOpsForPath(ctx context.Context, hubID, reqPath string, q url.Values, hubResp *desktopHistoryResponse, hubHdr http.Header) ([]journal.Op, bool) {
	ops, _, _, complete := hubHistoryPathData(ctx, hubID, reqPath, q, hubResp, hubHdr)
	return ops, complete
}

func hubHistoryPathData(ctx context.Context, hubID, reqPath string, q url.Values, hubResp *desktopHistoryResponse, hubHdr http.Header) ([]journal.Op, []desktopMoveSegment, bool, bool) {
	if hubResp != nil && hubResp.NextCursor == "" && !hasHistoryQueryFilter(q) {
		if !historyHasCausalMetadata(hubHdr, hubResp.Entries) {
			return nil, nil, false, false
		}
		segs, hasSegs, segsOK := parseDesktopHistorySegments(hubResp.Segments)
		if !segsOK {
			return nil, nil, false, false
		}
		ops := make([]journal.Op, 0, len(hubResp.Entries))
		for _, e := range hubResp.Entries {
			ops = append(ops, historyEntryToOp(e))
		}
		return ops, segs, hasSegs, true
	}
	var all []journal.Op
	var segs []desktopMoveSegment
	var hasSegs bool
	cursor := ""
	seenCursors := make(map[string]bool)
	for page := 0; page < maxDesktopCausalPages; page++ {
		pathQ := "/history?path=" + url.QueryEscape(reqPath) + "&n=500"
		if cursor != "" {
			pathQ += "&cursor=" + url.QueryEscape(cursor)
		}
		var probe desktopHistoryResponse
		hdr, ok := fetchHubProjectJSONWithHeader(ctx, hubID, pathQ, &probe)
		if !ok || !historyHasCausalMetadata(hdr, probe.Entries) {
			return nil, nil, false, false
		}
		if page == 0 {
			var segsOK bool
			segs, hasSegs, segsOK = parseDesktopHistorySegments(probe.Segments)
			if !segsOK {
				return nil, nil, false, false
			}
		}
		for _, e := range probe.Entries {
			all = append(all, historyEntryToOp(e))
		}
		if probe.NextCursor == "" {
			return all, segs, hasSegs, true
		}
		if seenCursors[probe.NextCursor] {
			return nil, nil, false, false
		}
		seenCursors[probe.NextCursor] = true
		cursor = probe.NextCursor
	}
	return nil, nil, false, false
}

func causalWinnerOpForPath(ops []journal.Op, reqPath string) (journal.Op, bool) {
	var best journal.Op
	found := false
	for _, op := range ops {
		if op.Path != reqPath {
			continue
		}
		if !found || journal.Less(best, op) {
			best = op
			found = true
		}
	}
	return best, found
}

func hasHistoryQueryFilter(q url.Values) bool {
	if q == nil {
		return true
	}
	for _, key := range []string{"cursor", "q", "user", "actor", "device", "since", "until", "exact"} {
		if q.Get(key) != "" {
			return true
		}
	}
	return false
}

const maxDesktopCausalPages = 200

func hubCausalWinnerForPath(ctx context.Context, hubID, reqPath string, q url.Values, hubResp *desktopHistoryResponse, hubHdr http.Header) (journal.Op, bool, bool) {
	ops, complete := hubHistoryOpsForPath(ctx, hubID, reqPath, q, hubResp, hubHdr)
	if !complete {
		return journal.Op{}, false, false
	}
	best, found := causalWinnerOpForPath(ops, reqPath)
	return best, found, true
}

func proxyHistoryOrLocal(vb *volumesBackend, localHandler http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		buf := &bufferedResponseWriter{}
		proxyProject(buf, r)
		if shouldFallbackToLocal(buf.status) {
			localHandler.ServeHTTP(w, r)
			return
		}
		if buf.status != 0 && buf.status != http.StatusOK {
			writeBuffered(w, buf, buf.body.Bytes(), false)
			return
		}
		st, unpushed, hasUnpushed := unpushedLocalState(vb, r.PathValue("project"))
		if !hasUnpushed {
			writeBuffered(w, buf, buf.body.Bytes(), false)
			return
		}

		var hubResp desktopHistoryResponse
		if err := json.Unmarshal(buf.body.Bytes(), &hubResp); err != nil {
			writeBuffered(w, buf, buf.body.Bytes(), false)
			return
		}

		q := r.URL.Query()
		reqN := 100
		if rawN := q.Get("n"); rawN != "" {
			if parsed, err := strconv.Atoi(rawN); err == nil && parsed >= 1 {
				reqN = parsed
			}
		}
		var foldTotal int
		if fm, err := st.FoldMeta(); err == nil {
			foldTotal = fm.TotalOps
		}
		localN := max(reqN, foldTotal+len(unpushed))
		localQ := url.Values{}
		for k, vals := range q {
			localQ[k] = append([]string(nil), vals...)
		}
		localQ.Set("n", strconv.Itoa(localN))

		localReq := r.Clone(r.Context())
		// Prevent localHandler's gzipResponses middleware from compressing the
		// internal JSON payload before we decode and merge unpushed local entries.
		localReq.Header.Del("Accept-Encoding")
		localReq.Header.Del("If-None-Match")
		uCopy := *r.URL
		uCopy.RawQuery = localQ.Encode()
		localReq.URL = &uCopy

		localBuf := &bufferedResponseWriter{}
		localHandler.ServeHTTP(localBuf, localReq)
		if localBuf.status != 0 && localBuf.status != http.StatusOK {
			writeBuffered(w, buf, buf.body.Bytes(), false)
			return
		}
		var localResp desktopHistoryResponse
		if err := json.Unmarshal(localBuf.body.Bytes(), &localResp); err != nil {
			writeBuffered(w, buf, buf.body.Bytes(), false)
			return
		}

		unpushedSet := make(map[desktopOpKey]bool, len(unpushed))
		for _, op := range unpushed {
			unpushedSet[desktopOpKey{device: op.Device, seq: op.Seq}] = true
		}
		localUnpushed := make([]desktopHistoryEntry, 0, len(unpushed))
		for _, e := range localResp.Entries {
			if unpushedSet[desktopOpKey{device: e.Device.ID, seq: e.Seq}] {
				localUnpushed = append(localUnpushed, e)
			}
		}

		reqPath := q.Get("path")
		updatedBlob := false
		if reqPath != "" {
			var bestLocal journal.Op
			hasLocal := false
			for _, op := range unpushed {
				if op.Path != reqPath {
					continue
				}
				if !hasLocal || journal.Less(bestLocal, op) {
					bestLocal = op
					hasLocal = true
				}
			}
			if hasLocal {
				bestHub, hasHub, complete := hubCausalWinnerForPath(r.Context(), r.PathValue("project"), reqPath, q, &hubResp, buf.header)
				if complete && (!hasHub || journal.Less(bestHub, bestLocal)) {
					if bestLocal.Kind == journal.KindDelete || bestLocal.Link != "" {
						empty := ""
						hubResp.CurrentBlob = &empty
					} else {
						blob := bestLocal.Blob
						hubResp.CurrentBlob = &blob
					}
					updatedBlob = true
				}
			}
		}
		if len(localUnpushed) == 0 {
			if !updatedBlob {
				writeBuffered(w, buf, buf.body.Bytes(), false)
				return
			}
			encoded, err := json.Marshal(hubResp)
			if err != nil {
				writeBuffered(w, buf, buf.body.Bytes(), false)
				return
			}
			writeBuffered(w, buf, encoded, true)
			return
		}

		seen := make(map[desktopOpKey]bool, len(hubResp.Entries))
		merged := make([]desktopHistoryEntry, 0, len(hubResp.Entries)+len(localUnpushed))
		for _, e := range hubResp.Entries {
			if e.Seq > 0 {
				seen[desktopOpKey{device: e.Device.ID, seq: e.Seq}] = true
			}
			merged = append(merged, e)
		}
		for _, e := range localUnpushed {
			if e.Seq > 0 && seen[desktopOpKey{device: e.Device.ID, seq: e.Seq}] {
				continue
			}
			merged = append(merged, e)
		}
		slices.SortStableFunc(merged, histEntryCompare)
		if len(merged) > reqN {
			merged = merged[:reqN]
			hubResp.NextCursor = encodeHistEntryCursor(merged[reqN-1])
		}
		hubResp.Entries = merged

		encoded, err := json.Marshal(hubResp)
		if err != nil {
			writeBuffered(w, buf, buf.body.Bytes(), false)
			return
		}
		writeBuffered(w, buf, encoded, true)
	}
}

type desktopHistFilter struct {
	prefix, needle, user, actor, device string
	since, until                        time.Time
}

func parseDesktopHistTime(s string, end bool) (time.Time, bool) {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		if end {
			t = t.Add(time.Nanosecond)
		}
		return t.UTC(), true
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return time.Time{}, false
	}
	if end {
		t = t.AddDate(0, 0, 1)
	}
	return t.UTC(), true
}

func parseDesktopHistFilter(q url.Values) (desktopHistFilter, bool) {
	f := desktopHistFilter{
		prefix: q.Get("prefix"),
		needle: strings.ToLower(q.Get("q")),
		user:   q.Get("user"),
		actor:  q.Get("actor"),
		device: q.Get("device"),
	}
	if f.actor != "" && f.actor != "agent" && f.actor != "human" {
		return f, false
	}
	if raw := q.Get("since"); raw != "" {
		t, ok := parseDesktopHistTime(raw, false)
		if !ok {
			return f, false
		}
		f.since = t
	}
	if raw := q.Get("until"); raw != "" {
		t, ok := parseDesktopHistTime(raw, true)
		if !ok {
			return f, false
		}
		f.until = t
	}
	return f, true
}

func (f desktopHistFilter) keepOp(op journal.Op) bool {
	if f.prefix != "" && !strings.HasPrefix(op.Path, strings.TrimSuffix(f.prefix, "/")+"/") {
		return false
	}
	if f.needle != "" && !strings.Contains(strings.ToLower(op.Path), f.needle) {
		return false
	}
	if f.user != "" && op.User != f.user {
		return false
	}
	if f.actor == "agent" && op.Session == "" {
		return false
	}
	if f.actor == "human" && op.Session != "" {
		return false
	}
	if f.device != "" && op.Device != f.device {
		return false
	}
	if !f.since.IsZero() && op.Time.Before(f.since) {
		return false
	}
	if !f.until.IsZero() && !op.Time.Before(f.until) {
		return false
	}
	return true
}

func desktopHistLocation(q url.Values) *time.Location {
	if name := q.Get("tz"); name != "" {
		if l, err := time.LoadLocation(name); err == nil {
			return l
		}
	}
	if raw := q.Get("offset"); raw != "" {
		if off, err := strconv.Atoi(raw); err == nil && off > -24*60 && off < 24*60 {
			return time.FixedZone("", off*60)
		}
	}
	return time.UTC
}

func proxyHistorySummaryOrLocal(vb *volumesBackend, localHandler http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		buf := &bufferedResponseWriter{}
		proxyProject(buf, r)
		if shouldFallbackToLocal(buf.status) {
			localHandler.ServeHTTP(w, r)
			return
		}
		if buf.status != 0 && buf.status != http.StatusOK {
			writeBuffered(w, buf, buf.body.Bytes(), false)
			return
		}
		hubID := r.PathValue("project")
		_, unpushed, hasUnpushed := unpushedLocalState(vb, hubID)
		if !hasUnpushed {
			writeBuffered(w, buf, buf.body.Bytes(), false)
			return
		}
		unpushed = dedupUnpushedWithHub(r.Context(), hubID, unpushed)
		if len(unpushed) == 0 {
			writeBuffered(w, buf, buf.body.Bytes(), false)
			return
		}

		var sum desktopHistorySummary
		if err := json.Unmarshal(buf.body.Bytes(), &sum); err != nil {
			writeBuffered(w, buf, buf.body.Bytes(), false)
			return
		}
		q := r.URL.Query()
		f, ok := parseDesktopHistFilter(q)
		if !ok {
			writeBuffered(w, buf, buf.body.Bytes(), false)
			return
		}

		loc := desktopHistLocation(q)
		allTime := q.Get("all") == "1"
		dayIndex := make(map[string]int, len(sum.Days))
		for i, d := range sum.Days {
			dayIndex[d.Date] = i
		}
		var start time.Time
		if len(sum.Days) > 0 {
			if parsed, err := time.ParseInLocation("2006-01-02", sum.Days[0].Date, loc); err == nil {
				start = parsed
			}
		}

		addedDevs := make(map[string]bool)
		addedAny := false
		for _, op := range unpushed {
			if !f.keepOp(op) {
				continue
			}
			if !allTime && !start.IsZero() && op.Time.Before(start) {
				continue
			}
			dayIdx, inChart := dayIndex[op.Time.In(loc).Format("2006-01-02")]
			if !inChart && (!allTime || (!start.IsZero() && !op.Time.Before(start))) {
				continue
			}
			addedAny = true
			sum.Total++
			addedDevs[op.Device] = true
			agent := op.Session != ""
			if agent {
				sum.Agent++
			} else {
				sum.Human++
			}
			if inChart {
				if agent {
					sum.Days[dayIdx].Agent++
				} else {
					sum.Days[dayIdx].Human++
				}
			}
		}
		if !addedAny {
			writeBuffered(w, buf, buf.body.Bytes(), false)
			return
		}

		checkQ := url.Values{}
		for _, key := range []string{"prefix", "q", "user", "actor", "since", "until"} {
			if v := q.Get(key); v != "" {
				checkQ.Set(key, v)
			}
		}
		if !allTime && !start.IsZero() {
			sinceBound := start.UTC().Format(time.RFC3339)
			if f.since.IsZero() || start.After(f.since) {
				checkQ.Set("since", sinceBound)
			}
		}
		checkQ.Set("n", "1")
		for dev := range addedDevs {
			dq := url.Values{}
			for k, vals := range checkQ {
				dq[k] = append([]string(nil), vals...)
			}
			dq.Set("device", dev)
			var probe desktopHistoryResponse
			if fetchHubProjectJSON(r.Context(), hubID, "/history?"+dq.Encode(), &probe) && len(probe.Entries) == 0 {
				sum.Devices++
			}
		}

		encoded, err := json.Marshal(sum)
		if err != nil {
			writeBuffered(w, buf, buf.body.Bytes(), false)
			return
		}
		writeBuffered(w, buf, encoded, true)
	}
}

func proxyHistoryEmptiedOrLocal(vb *volumesBackend, localHandler http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		buf := &bufferedResponseWriter{}
		proxyProject(buf, r)
		if shouldFallbackToLocal(buf.status) {
			localHandler.ServeHTTP(w, r)
			return
		}
		if buf.status != 0 && buf.status != http.StatusOK {
			writeBuffered(w, buf, buf.body.Bytes(), false)
			return
		}
		hubID := r.PathValue("project")
		_, unpushed, hasUnpushed := unpushedLocalState(vb, hubID)
		if !hasUnpushed {
			writeBuffered(w, buf, buf.body.Bytes(), false)
			return
		}
		unpushed = dedupUnpushedWithHub(r.Context(), hubID, unpushed)
		if len(unpushed) == 0 {
			writeBuffered(w, buf, buf.body.Bytes(), false)
			return
		}

		var hubEmptied desktopHistoryEmptied
		if err := json.Unmarshal(buf.body.Bytes(), &hubEmptied); err != nil {
			writeBuffered(w, buf, buf.body.Bytes(), false)
			return
		}
		emptiedSet := make(map[string]bool, len(hubEmptied.Paths))
		for _, p := range hubEmptied.Paths {
			emptiedSet[p] = true
		}

		latestByPath := make(map[string]journal.Op)
		unpushedByPath := make(map[string][]journal.Op)
		for _, op := range unpushed {
			unpushedByPath[op.Path] = append(unpushedByPath[op.Path], op)
			cur, ok := latestByPath[op.Path]
			if !ok || journal.Less(cur, op) {
				latestByPath[op.Path] = op
			}
		}

		for p, op := range latestByPath {
			hubOps, segs, hasSegs, complete := hubHistoryPathData(r.Context(), hubID, p, nil, nil, nil)
			if !complete {
				continue
			}
			if bestHub, hasHub := causalWinnerOpForPath(hubOps, p); hasHub && journal.Less(op, bestHub) {
				continue
			}
			if op.Kind != journal.KindPut || op.Link != "" || op.Size > 0 {
				delete(emptiedSet, p)
				continue
			}
			var localOps []journal.Op
			if hasSegs {
				seenSegPath := make(map[string]bool, len(segs))
				for _, seg := range segs {
					if seenSegPath[seg.Path] {
						continue
					}
					seenSegPath[seg.Path] = true
					for _, lop := range unpushedByPath[seg.Path] {
						if inDesktopSegments(segs, lop.Path, lop.Time) {
							localOps = append(localOps, lop)
						}
					}
				}
			} else {
				hasHubAncestor := false
				for _, hop := range hubOps {
					if hop.Path != p {
						hasHubAncestor = true
						break
					}
				}
				if hasHubAncestor {
					// Legacy hub without move segments: fail closed rather than guessing boundaries.
					continue
				}
				localOps = unpushedByPath[p]
			}
			seenOps := make(map[desktopOpKey]bool, len(hubOps)+len(localOps))
			combined := make([]journal.Op, 0, len(hubOps)+len(localOps))
			for _, lop := range localOps {
				if lop.Seq > 0 {
					seenOps[desktopOpKey{device: lop.Device, seq: lop.Seq}] = true
				}
				combined = append(combined, lop)
			}
			for _, hop := range hubOps {
				if hop.Seq > 0 && seenOps[desktopOpKey{device: hop.Device, seq: hop.Seq}] {
					continue
				}
				combined = append(combined, hop)
			}
			slices.SortStableFunc(combined, func(a, b journal.Op) int {
				switch {
				case journal.Less(a, b):
					return -1
				case journal.Less(b, a):
					return 1
				}
				return 0
			})
			hadContent := false
			for i := len(combined) - 1; i >= 0; i-- {
				cop := combined[i]
				// Match hub HistoryEmptied / handleHistoryEmptied: only a delete of p ends
				// history; non-empty puts anywhere in p's move chain (inSegments) count.
				if cop.Path == p && cop.Kind == journal.KindDelete {
					break
				}
				if cop.Kind == journal.KindPut && cop.Link == "" && cop.Size > 0 {
					hadContent = true
					break
				}
			}
			if hadContent {
				emptiedSet[p] = true
			} else {
				delete(emptiedSet, p)
			}
		}

		out := make([]string, 0, len(emptiedSet))
		for p := range emptiedSet {
			out = append(out, p)
		}
		sort.Strings(out)
		encoded, err := json.Marshal(desktopHistoryEmptied{Paths: out})
		if err != nil {
			writeBuffered(w, buf, buf.body.Bytes(), false)
			return
		}
		writeBuffered(w, buf, encoded, true)
	}
}
