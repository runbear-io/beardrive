package webapp

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/runbear-io/beardrive/internal/config"
	"github.com/runbear-io/beardrive/internal/journal"
	"github.com/runbear-io/beardrive/internal/remote"
)

const errLegacyJournalMsg = "legacy journal sync protocol removed; upgrade CLI: brew upgrade beardrive\n"

type scopeForbiddenError struct {
	msg string
}

func (e *scopeForbiddenError) Error() string { return e.msg }

type syncPushRequest struct {
	Ops []journal.Op `json:"ops"`
}

// handleSyncPush serves POST /api/p/{project}/sync/push.
// Validates caller device ownership, text/path hygiene, author identity, and
// per-folder write permissions before committing atomically to OpStore.
func (s *Server) handleSyncPush(v *volume, w http.ResponseWriter, r *http.Request) {
	rs := storeSource(v, w)
	if rs == nil {
		return
	}
	opsStore := rs.ops
	if opsStore == nil {
		http.Error(w, "op store unavailable on this server", http.StatusNotImplemented)
		return
	}
	if !s.Upload.Enabled {
		http.Error(w, "uploads are disabled on this server", http.StatusForbidden)
		return
	}
	dev := deviceID(r)
	if !validDeviceID(dev) {
		http.Error(w, "a sync push must identify a valid device (X-Bdrive-Device)", http.StatusBadRequest)
		return
	}
	if !s.ownDevice(w, r, dev) {
		return
	}

	project := projectID(r)
	if err := opsStore.EnsureBackfilled(r.Context(), project, rs.Backend); err != nil {
		storageErr(w, http.StatusBadGateway, "storage is temporarily unavailable", err)
		return
	}

	if r.ContentLength > maxInflatedPut {
		http.Error(w, "sync push body exceeds this hub's limit", http.StatusRequestEntityTooLarge)
		return
	}
	body, inflated, ok := storePutBody(w, r)
	if !ok {
		return
	}
	tmp, size, _, err := spool(io.LimitReader(body, maxInflatedPut+1))
	if err != nil {
		if inflated {
			http.Error(w, "could not decompress the body", http.StatusBadRequest)
		} else {
			storageErr(w, http.StatusBadGateway, "could not read sync push body", err)
		}
		return
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	if size > maxInflatedPut {
		http.Error(w, "sync push body exceeds this hub's limit", http.StatusRequestEntityTooLarge)
		return
	}

	var req syncPushRequest
	if err := json.NewDecoder(tmp).Decode(&req); err != nil {
		http.Error(w, "invalid sync push JSON: "+err.Error(), http.StatusBadRequest)
		return
	}

	for _, op := range req.Ops {
		if msg, code := validateIncomingOp(dev, op); code != 0 {
			http.Error(w, msg, code)
			return
		}
	}
	if !s.opsNameTheirAuthor(w, r, req.Ops) {
		return
	}

	res, ok := s.commitAndPublishSyncOps(v, rs, w, r, dev, req.Ops, false)
	if !ok {
		return
	}

	resp := map[string]any{
		"ok":        true,
		"committed": len(res.Committed),
		"skipped":   res.Skipped,
		"seq":       res.Seq,
		"rev":       res.Rev,
	}
	stampReceipt(w, resp, res.Receipt)
	writeJSON(w, resp)
}

func validateIncomingOp(dev string, op journal.Op) (string, int) {
	if op.Seq <= 0 || op.Lamport < 0 || op.Lamport >= journal.MaxValidLamport {
		return "op carries invalid seq or lamport clock", http.StatusBadRequest
	}
	if op.Kind != journal.KindPut && op.Kind != journal.KindDelete {
		return fmt.Sprintf("invalid op kind %q", op.Kind), http.StatusBadRequest
	}
	if !journal.SafePath(op.Path) || config.ReservedPath(op.Path) {
		return fmt.Sprintf("journal names an invalid path %q", op.Path), http.StatusBadRequest
	}
	if !journal.SafeText(op.Note) || !journal.SafeText(op.Author) ||
		!journal.SafeText(op.UserName) || !journal.SafeText(op.Session) {
		return "journal carries invalid text", http.StatusBadRequest
	}
	if dev != "" && op.Device != "" && canonDeviceID(op.Device) != dev {
		return "op device does not match pushing device", http.StatusForbidden
	}
	return "", 0
}

func (s *Server) commitAndPublishSyncOps(v *volume, rs *RemoteSource, w http.ResponseWriter, r *http.Request, dev string, ops []journal.Op, requireKeepExisting bool) (CommitOpsResult, bool) {
	opsStore := rs.ops
	project := projectID(r)
	pObj, hasProj := projectFromCtx(r)
	org := ""
	if hasProj {
		org = pObj.Org
	} else {
		org = s.orgOf(project)
	}
	wantGrantKeys := make(map[string]struct{}, len(ops))
	for _, op := range ops {
		if isBlobSHA(op.Blob) {
			wantGrantKeys["blobs/"+op.Blob] = struct{}{}
		}
	}
	s.reconcileGrantsForKeys(r.Context(), project, rs.Backend, wantGrantKeys)

	reserved := s.reservedBytes(org)
	var billed int64
	if len(ops) == 0 && !requireKeepExisting {
		if err := s.quota().CheckWrite(org, reserved); err != nil {
			http.Error(w, err.Error(), http.StatusForbidden)
			return CommitOpsResult{}, false
		}
	}

	baseLevel := PermAdmin
	if hasProj {
		if b, ok := basePermFromCtx(r); ok {
			baseLevel = b
		} else {
			baseLevel = s.projectPermOf(r, pObj)
		}
	}
	email := normEmail(s.requestUser(r).Email)
	if hasProj && isAppPrincipal(email) {
		pObj = s.honoredGrants(pObj, email)
	}
	scopeHeader := r.Header.Get(remote.PermsCapability)
	hasFolderRules := hasProj && len(pObj.Folders) > 0 && baseLevel != PermAdmin

	// Reserve worst-case bytes under resMu before CommitOps so concurrent pushes
	// in the same org cannot oversubscribe quota while Postgres project_seq
	// FOR UPDATE and writer connections stay outside billing/network I/O.
	// If the worst-case reservation is refused (e.g. replayed duplicates),
	// ScopeCheck reserves the exact deduplicated committed bytes instead.
	preCheckedQuotaOK := false
	var reservedGrantKey string
	defer func() {
		if reservedGrantKey != "" {
			s.claimGrant(project, reservedGrantKey)
		}
	}()
	if len(ops) > 0 {
		if encodedAll, merr := json.Marshal(ops); merr == nil {
			worstCase := int64(len(encodedAll))
			key := "sync-push/" + randHex(8)
			err := s.reserveIfFits(project, org, key, worstCase, 2*time.Minute)
			if err != nil && s.reservedBytes(org) > 0 {
				s.reconcileGrants(r.Context(), project, rs.Backend)
				err = s.reserveIfFits(project, org, key, worstCase, 2*time.Minute)
			}
			if err == nil {
				preCheckedQuotaOK = true
				reservedGrantKey = key
			}
		}
	}

	res, err := opsStore.CommitOps(r.Context(), CommitOpsRequest{
		Project:             project,
		JournalDev:          dev,
		Ops:                 ops,
		RequireKeepExisting: requireKeepExisting,
		ScopeCheck: func(newOps []journal.Op) error {
			if hasFolderRules {
				for _, op := range newOps {
					if atLeast(folderLevel(pObj, email, op.Path, baseLevel), PermWrite) {
						continue
					}
					msg := fmt.Sprintf("you have read-only access to %q in this project", op.Path)
					if scopeHeader == "" {
						msg += " — and this version of bdrive cannot handle a read-only folder, " +
							"so it will stay pull-only here: upgrade bdrive"
					}
					return &scopeForbiddenError{msg: msg}
				}
			}
			encoded, merr := json.Marshal(newOps)
			if merr != nil {
				return merr
			}
			billed = int64(len(encoded))
			if !preCheckedQuotaOK {
				key := "sync-push/" + randHex(8)
				if err := s.reserveIfFits(project, org, key, billed, 2*time.Minute); err != nil {
					return &scopeForbiddenError{msg: err.Error()}
				}
				reservedGrantKey = key
			}
			return nil
		},
	})
	if err != nil {
		var sfe *scopeForbiddenError
		switch {
		case errors.As(err, &sfe):
			http.Error(w, sfe.Error(), http.StatusForbidden)
		case errors.Is(err, errTruncatesOps):
			w.Header().Set("Retry-After", "60")
			http.Error(w, "a journal is append-only; this body drops ops the hub already holds", http.StatusConflict)
		case errors.Is(err, errRedefinesOp):
			ver := trimText(r.Header.Get(remote.ClientVersionHeader), 64)
			if !journal.SafeText(ver) {
				ver = ""
			}
			var re *redefinesOpError
			conflictSeq := int64(0)
			if errors.As(err, &re) {
				conflictSeq = re.seq
			}
			log.Printf("sync_push 409 redefines_op: project=%s journal_dev=%s client_ver=%q conflict_seq=%d op_count=%d",
				trimText(project, 64), trimText(dev, 64), ver, conflictSeq, len(ops))
			w.Header().Set("Retry-After", "60")
			http.Error(w, "a journal is append-only; this push redefines committed ops", http.StatusConflict)
		case errors.Is(err, errInvalidOp):
			http.Error(w, err.Error(), http.StatusBadRequest)
		default:
			storageErr(w, http.StatusBadGateway, "could not commit ops", err)
		}
		return CommitOpsResult{}, false
	}

	s.observeDevice(r)
	v.invalidate()

	if len(res.Committed) > 0 {
		s.quota().RecordUsage(org, billed)
		s.noteQuotaChange()
		if reservedGrantKey != "" {
			s.claimGrant(project, reservedGrantKey)
			reservedGrantKey = ""
		}
		puts, deletes := 0, 0
		seenPath := make(map[string]struct{}, len(res.Committed))
		paths := make([]string, 0, len(res.Committed))
		for _, op := range res.Committed {
			if op.Kind == journal.KindDelete {
				deletes++
			} else {
				puts++
			}
			if _, ok := seenPath[op.Path]; !ok {
				seenPath[op.Path] = struct{}{}
				paths = append(paths, op.Path)
			}
		}
		if ev, ok := changeEventFor(r, "sync", paths, puts, deletes); ok {
			ev.Receipt = res.Receipt
			ev.Seq = res.Seq
			ev.Rev = res.Rev
			if !ev.More && len(paths) <= eventPathLimit {
				files := buildChangeDeltasFromTouched(paths, res.Touched)
				probe := ev
				probe.Files = files
				if b, err := json.Marshal(struct {
					Change changeEvent `json:"change"`
				}{Change: probe}); err == nil && len(b) <= maxRelayFrame {
					ev.Files = files
				}
			}
			s.events().publish(project, ev)
		}
		s.captureChange(r, "sync", puts, deletes)
		for _, p := range paths {
			if dataExt(p) {
				s.dataApplyAsync(project)
				break
			}
		}
		s.notifyRoomExternalWrite(project, paths)
		s.scheduleArchive(project, rs.Backend)
	}
	return res, true
}

func buildChangeDeltasFromTouched(paths []string, touched map[string]FileInfo) []changeFileDelta {
	out := make([]changeFileDelta, 0, len(paths))
	for _, p := range paths {
		if fi, ok := touched[p]; ok {
			out = append(out, changeFileDelta{
				Path:     p,
				Op:       "put",
				Sha:      fi.Blob,
				Seq:      fi.Seq,
				Size:     fi.Size,
				Time:     fi.Time,
				User:     fi.User,
				UserName: fi.UserName,
				Author:   fi.Author,
				Device:   fi.Device,
				Link:     fi.Link,
			})
		} else {
			out = append(out, changeFileDelta{
				Path: p,
				Op:   "delete",
			})
		}
	}
	return out
}

// handleSyncPull serves GET /api/p/{project}/sync/pull?after_seq=<n>&limit=<m>.
// Returns paginated ops committed after after_seq filtered by caller visibility.
func (s *Server) handleSyncPull(v *volume, w http.ResponseWriter, r *http.Request) {
	rs := storeSource(v, w)
	if rs == nil {
		return
	}
	opsStore := rs.ops
	if opsStore == nil {
		http.Error(w, "op store unavailable on this server", http.StatusNotImplemented)
		return
	}
	s.refreshDevice(r)
	project := projectID(r)
	if err := opsStore.EnsureBackfilled(r.Context(), project, rs.Backend); err != nil {
		storageErr(w, http.StatusBadGateway, "storage is temporarily unavailable", err)
		return
	}

	var afterSeq int64
	if raw := r.URL.Query().Get("after_seq"); raw != "" {
		var err error
		afterSeq, err = strconv.ParseInt(raw, 10, 64)
		if err != nil || afterSeq < 0 {
			http.Error(w, "invalid after_seq", http.StatusBadRequest)
			return
		}
	}
	limit := 5000
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 10000 {
			http.Error(w, "invalid limit", http.StatusBadRequest)
			return
		}
		limit = n
	}

	vis := s.visibility(r)
	res, err := opsStore.PullOps(r.Context(), project, afterSeq, limit, vis)
	if err != nil {
		storageErr(w, http.StatusBadGateway, "could not pull ops", err)
		return
	}
	tag := ""
	if pObj, ok := projectFromCtx(r); ok {
		tag = scopeTag(pObj, normEmail(s.requestUser(r).Email), s.projectPermOf(r, pObj))
	}
	ops := res.Ops
	if ops == nil {
		ops = []journal.Op{}
	}
	resp := map[string]any{
		"ops":       ops,
		"next_seq":  res.NextSeq,
		"has_more":  res.HasMore,
		"scope_tag": tag,
	}
	dev := deviceID(r)
	if validDeviceID(dev) && s.ownsDevice(r, dev) && (s.Device.ID == "" || dev != canonDeviceID(s.Device.ID)) {
		maxSeq, _, _, found, herr := opsStore.JournalHead(r.Context(), project, dev)
		if herr != nil {
			storageErr(w, http.StatusBadGateway, "could not read device journal head", herr)
			return
		}
		var ownMaxSeq int64
		if found {
			ownMaxSeq = maxSeq
		}
		resp["own_max_seq"] = ownMaxSeq
	}
	writeJSON(w, resp)
}

// handleSyncSnapshot serves GET /api/p/{project}/sync/snapshot?after_path=<tok>&limit=<m>.
// Returns paginated live files anchored to a single snapshot (seq, max_lamport, own_max_seq)
// filtered by caller visibility, with X-Bdrive-Snapshot: 1 on every response.
func (s *Server) handleSyncSnapshot(v *volume, w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Bdrive-Snapshot", "1")
	rs := storeSource(v, w)
	if rs == nil {
		return
	}
	opsStore := rs.ops
	if opsStore == nil {
		http.Error(w, "op store unavailable on this server", http.StatusNotImplemented)
		return
	}
	s.refreshDevice(r)
	project := projectID(r)
	if err := opsStore.EnsureBackfilled(r.Context(), project, rs.Backend); err != nil {
		storageErr(w, http.StatusBadGateway, "storage is temporarily unavailable", err)
		return
	}

	afterPath := r.URL.Query().Get("after_path")
	limit := 5000
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 10000 {
			http.Error(w, "invalid limit", http.StatusBadRequest)
			return
		}
		limit = n
	}

	ownedDev := ""
	dev := deviceID(r)
	if validDeviceID(dev) && s.ownsDevice(r, dev) && (s.Device.ID == "" || dev != canonDeviceID(s.Device.ID)) {
		ownedDev = dev
	}

	vis := s.visibility(r)
	res, err := opsStore.SnapshotFiles(r.Context(), project, ownedDev, afterPath, limit, vis)
	if errors.Is(err, errInvalidSnapshotCursor) {
		http.Error(w, "invalid after_path", http.StatusBadRequest)
		return
	}
	if err != nil {
		storageErr(w, http.StatusBadGateway, "could not load snapshot", err)
		return
	}

	tag := ""
	if pObj, ok := projectFromCtx(r); ok {
		tag = scopeTag(pObj, normEmail(s.requestUser(r).Email), s.projectPermOf(r, pObj))
	}
	ops := res.Ops
	if ops == nil {
		ops = []journal.Op{}
	}
	resp := map[string]any{
		"ops":         ops,
		"next_path":   res.NextPath,
		"has_more":    res.HasMore,
		"seq":         res.Seq,
		"max_lamport": res.MaxLamport,
		"scope_tag":   tag,
	}
	if res.HasOwnMaxSeq {
		resp["own_max_seq"] = res.OwnMaxSeq
	}
	writeJSON(w, resp)
}
