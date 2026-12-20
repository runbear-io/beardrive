package webapp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/reearth/ygo/crdt"
	"github.com/runbear-io/beardrive/internal/remote"
)

// A publication belongs to a single file operation. Neither the reference
// nor the room state is accepted from a device or exported in its journal.
type roomPublication struct {
	project, path, sha, digest string
}

type snapshotPutState struct {
	publication *roomPublication
	raw         []byte
	stage       func() error
	mirror      func(context.Context) error
}

// Keep each backend request within the legacy history-object limit. Bound
// the complete reconstruction too, including references read from SQL.
const defaultRoomReadLimit = 8 * maxHistoryBytes

var errRoomHistoryTooLarge = errors.New("editing history exceeds the hub's read limit")

var errLegacyRoomSize = errors.New("editing history exceeds the 8 MiB compatibility limit; drain older hubs and disable collab.legacy_history before saving")

func roomStateHash(state []byte) string {
	sum := sha256.Sum256(state)
	return hex.EncodeToString(sum[:])
}

// Small states need only the digest. Larger ones carry their exact size
// so readers and the orphan collector can enumerate parts without listing.
func roomStateRef(state []byte) (string, error) {
	if len(state) == 0 {
		return "", fmt.Errorf("room state size %d outside supported range", len(state))
	}
	ref := roomStateHash(state)
	if len(state) > maxHistoryBytes {
		ref += ":" + strconv.Itoa(len(state))
	}
	return ref, nil
}

type roomObject struct {
	hash string
	size int
}

func parseRoomObject(ref string) (roomObject, error) {
	hash, size, large := strings.Cut(ref, ":")
	invalid := errors.New("invalid room state reference")
	if len(hash) != sha256.Size*2 {
		return roomObject{}, invalid
	}
	if _, err := hex.DecodeString(hash); err != nil || strings.ToLower(hash) != hash {
		return roomObject{}, invalid
	}
	obj := roomObject{hash: hash}
	if large {
		n, err := strconv.Atoi(size)
		if err != nil || n <= maxHistoryBytes || strconv.Itoa(n) != size {
			return roomObject{}, invalid
		}
		obj.size = n
	}
	return obj, nil
}
func (o roomObject) parts() int { return 1 + (o.size-1)/maxHistoryBytes }
func (o roomObject) key(i int) string {
	key := "ydoc/state/" + o.hash
	if i > 0 {
		return key + "-" + strconv.Itoa(i)
	}
	return key
}

// stageRoomState completes before CommitOps acquires the project writer.
// Interrupted uploads leave a pending row, never a visible file version.
func (s *Server) stageRoomState(ctx context.Context, project string, state []byte) (string, error) {
	if s.Collab.LegacyHistory && len(state) > maxHistoryBytes {
		return "", errLegacyRoomSize
	}
	ref, err := roomStateRef(state)
	if err != nil {
		return "", err
	}
	ops := s.projectOpStore(project)
	be, ok := s.projectBackend(project)
	if !ok || ops == nil {
		return "", errors.New("room store unavailable")
	}
	if err := ops.pinRoomState(ctx, project, ref); err != nil {
		return "", err
	}
	obj, _ := parseRoomObject(ref)
	for i := range obj.parts() {
		part := state[i*maxHistoryBytes : min((i+1)*maxHistoryBytes, len(state))]
		if err := be.Put(ctx, obj.key(i), bytes.NewReader(part), int64(len(part))); err != nil {
			return "", err
		}
	}
	return ref, nil
}

func (s *Server) loadRoomState(ctx context.Context, project, ref string) ([]byte, error) {
	obj, err := parseRoomObject(ref)
	if err != nil {
		return nil, err
	}
	be, ok := s.projectBackend(project)
	if !ok {
		return nil, errors.New("room state storage unavailable")
	}
	// Never reject a save because a long editing session accumulated
	// tombstones. Refuse oversized cold reads before allocating any buffer.
	limit := s.Collab.HistoryReadLimit
	if limit == 0 {
		limit = defaultRoomReadLimit
	}
	if limit < maxHistoryBytes || obj.size > limit {
		return nil, fmt.Errorf("%w: need %d bytes, collab.history_read_limit is %d", errRoomHistoryTooLarge, obj.size, limit)
	}
	var data bytes.Buffer
	if obj.size > 0 {
		data.Grow(obj.size)
	}
	for i := range obj.parts() {
		r, err := be.Get(ctx, obj.key(i))
		if err != nil {
			return nil, fmt.Errorf("read committed room state: %w", err)
		}
		limit := maxHistoryBytes
		if obj.size > 0 {
			limit = min(limit, obj.size-i*maxHistoryBytes)
		}
		n, err := io.Copy(&data, io.LimitReader(r, int64(limit)+1))
		r.Close()
		if err != nil {
			return nil, err
		}
		if n > int64(limit) || obj.size > 0 && n != int64(limit) {
			return nil, errors.New("invalid room state part length")
		}
	}
	if roomStateHash(data.Bytes()) != obj.hash {
		return nil, errors.New("committed room state checksum mismatch")
	}
	return data.Bytes(), nil
}

func (s *Server) boundRoomState(ctx context.Context, project, path, sha, win string) ([]byte, error) {
	ops := s.projectOpStore(project)
	if ops == nil {
		return nil, nil
	}
	ref, err := ops.roomStateDigest(ctx, project, path, sha, win)
	if err != nil || ref == "" {
		return nil, err
	}
	return s.loadRoomState(ctx, project, ref)
}

func (s *Server) roomStateForProof(ctx context.Context, project, path, sha, win string) []byte {
	state, err := s.boundRoomState(ctx, project, path, sha, win)
	if err != nil {
		return nil
	}
	if state != nil {
		return state
	}
	return s.roomHistory(ctx, project, sha)
}

// Every contender must use the winning Yjs items, including when two
// candidates spell identical text with different client IDs.
func (s *Server) claimVersion(ctx context.Context, project, path, sha, win string, state []byte) ([]byte, error) {
	ops := s.projectOpStore(project)
	if ops == nil {
		return nil, errors.New("missing operation store")
	}
	if ref, err := ops.roomStateDigest(ctx, project, path, sha, win); err != nil {
		return nil, err
	} else if ref != "" {
		return s.loadRoomState(ctx, project, ref)
	}
	ref, err := s.stageRoomState(ctx, project, state)
	if err != nil {
		return nil, err
	}
	if s.Collab.LegacyHistory {
		snap := &snapshotPutState{mirror: s.legacyMirror(project, sha, state)}
		ctx = context.WithValue(ctx, snapshotPutStateKey{}, snap)
	}
	winner, err := ops.claimRoomState(ctx, project, path, sha, win, ref)
	if err != nil {
		return nil, err
	}
	if winner != ref {
		return s.loadRoomState(ctx, project, winner)
	}
	return state, nil
}

// An error at COMMIT can leave the mirror visible without its SQL binding.
// Scope the scratch ID to the actual splice inputs, not the journal clock:
// another device can republish identical bytes before the retry. A different
// path or prior document must get new items. Use the upper half of JS-safe integers,
// disjoint from the 32-bit IDs generated by ordinary editors.
func legacySeedDoc(project, path, sha string, prior []byte) *crdt.Doc {
	h := sha256.New()
	for _, field := range []string{"beardrive/seed/v1", project, path, sha} {
		io.WriteString(h, field)
		h.Write([]byte{0})
	}
	h.Write(prior)
	id := binary.BigEndian.Uint64(h.Sum(nil))>>12 | 1<<52
	return crdt.New(crdt.WithClientID(crdt.ClientID(id)))
}

// The old reader can address only one history per content hash. Never
// overwrite another document's items, even if a later SQL commit fails.
// The head itself advances only inside the version transaction.
func (s *Server) legacyMirror(project, sha string, state []byte) func(context.Context) error {
	// Resolve the backend before entering the SQL transaction. Resolving a
	// project can itself need a database connection.
	be, _ := s.projectBackend(project)
	return func(ctx context.Context) error { return stageLegacyMirror(ctx, be, sha, state) }
}

func stageLegacyMirror(ctx context.Context, be remote.Backend, sha string, state []byte) error {
	cp, ok := be.(remote.ConditionalPutter)
	if !ok {
		return errors.New("legacy history requires conditional object writes")
	}
	key := historyKey(sha)
	_, err := cp.PutIf(ctx, key, bytes.NewReader(state), int64(len(state)), remote.VersionAbsent)
	if !errors.Is(err, remote.ErrVersionMismatch) {
		return err
	}
	// Undo can return to an earlier byte sequence. Advance that mirror
	// only when the new state includes all earlier items and deletions.
	rc, version, err := cp.GetVersioned(ctx, key)
	if err != nil {
		return err
	}
	prior, err := io.ReadAll(io.LimitReader(rc, maxHistoryBytes+1))
	rc.Close()
	if err != nil {
		return err
	}
	if bytes.Equal(prior, state) {
		return nil
	}
	if len(prior) > maxHistoryBytes || !knows(state, prior) {
		return errors.New("another editing history already uses this legacy key; drain older hubs and disable collab.legacy_history before saving")
	}
	if knows(prior, state) {
		return nil
	}
	_, err = cp.PutIf(ctx, key, bytes.NewReader(state), int64(len(state)), version)
	return err
}
