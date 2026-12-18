package webapp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/reearth/ygo/crdt"
)

/*
A room's document is bound to the committed version it spells.

With an op store, the Yjs state a room builds from is not filed under the
blob it spells: two paths holding the same bytes, or one path taken back to
an older version, would then share one history, and a browser reconnecting
with a different history that spells the same text duplicates the whole file
when the CRDT keeps both. The state is instead bound to (path, win) — the
journal op that produced the version — inside the commit that writes it
(putRoomState) or, for a version somebody else wrote, by compare-and-swap on
that same key (claimVersion): whichever process binds first has bound it,
and every other one builds from that state or does not build at all.

Without an op store the legacy ydoc/<sha> history is all there is.
*/

// textBlob is the blob id a text is stored under.
func textBlob(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// currentRoomHead is the newest version any room bound for path and, with
// an op store, the digest of its state. A project without an op store, or a
// path whose only head predates binding, reads the legacy head record.
func (s *Server) currentRoomHead(ctx context.Context, project, path string) (roomHeadRec, string, error) {
	if ops := s.projectOpStore(project); ops != nil {
		head, digest, err := ops.roomHeadDigest(ctx, project, path)
		if err != nil {
			return roomHeadRec{}, "", err
		}
		if head.SHA != "" {
			return head, digest, nil
		}
	}
	return s.roomHeadRecord(ctx, project, path), "", nil
}

// putRoomState writes text, which state must spell, through the upload door
// conditional on base, and binds state to the version the write commits.
// sha is the version written: the one the commit published when it bound
// the state, so it names the bytes state spells and never a head read
// beside the write.
func (s *Server) putRoomState(ctx context.Context, who User, project, path, text, base string, state []byte) (w *memWriter, sha string) {
	bound := s.projectOpStore(project) != nil
	snap := &snapshotPutState{}
	if bound {
		snap.raw = state
	}
	w = s.putAsWithState(ctx, who, project, path, text, base, snap)
	if w.code != http.StatusOK {
		return w, ""
	}
	if p := snap.publication; p != nil {
		return w, p.sha
	}
	sha = reportedSha(w)
	if !bound {
		s.storeRoomHistory(ctx, project, path, sha, state)
	}
	return w, sha
}

// recordRoomState binds state to the current version of path when that
// version is sha and state spells it: a version somebody else committed,
// which no write of this process could bind inside its commit. Losing the
// compare-and-swap is fine — the version then has a document already.
func (s *Server) recordRoomState(ctx context.Context, project, path, sha string, state []byte) {
	if s.projectOpStore(project) == nil {
		s.storeRoomHistory(ctx, project, path, sha, state)
		return
	}
	if sha == "" || ctx.Err() != nil {
		return
	}
	if text, ok := replayed(state); !ok || textBlob(text) != sha {
		return
	}
	_, fi, found, err := s.roomFileInfo(ctx, project+"/"+path)
	if err != nil || !found || fi.Blob != sha {
		return
	}
	if _, err := s.claimVersion(ctx, project, path, sha, fileWin(fi, path), state); err != nil {
		log.Printf("bdrive: binding room state %s/%s: %v", project, path, err)
	}
}

// reconcileBound is a final snapshot's merge written with its document: the
// captured state, which spells text, spliced to target on a scratch copy and
// bound to the version the write commits. Reports whether it settled the
// room. If the captured state cannot be reconciled the caller parks the text.
func (s *Server) reconcileBound(ctx context.Context, room string, who User, text, target, theirSha string, captured []byte, park func()) bool {
	project, path, _ := strings.Cut(room, "/")
	tmp, ok := docFrom(captured)
	if !ok {
		return false
	}
	txt := tmp.GetText("body")
	if txt.ToString() != text {
		return false
	}
	delta, err := spliceScratchDelta(tmp, txt, text, target)
	if err != nil {
		return false
	}
	// The last chance to keep this text: refused again, it is parked.
	w, sha := s.putRoomState(ctx, who, project, path, target, theirSha, tmp.EncodeStateAsUpdate())
	if w.code != http.StatusOK {
		park()
		return true
	}
	if sha == "" {
		s.moveDoc(ctx, room, text, target, theirSha, false, true)
		return true
	}
	// Nobody is connected in a final snapshot: the held document takes the
	// same items the write bound, so a room reopened before it unloads
	// replays onto them.
	if doc, _, held := s.rooms().get(room); held && doc.GetText("body").ToString() == text {
		if len(delta) > 0 {
			if err := crdt.ApplyUpdateV1(doc, delta, moveDocOrigin); err != nil {
				return true
			}
		}
		s.rooms().rebase(room, sha)
	}
	return true
}

// containsVersion reports whether doc already holds every item of the
// document bound to version (sha, win) of path — the test for "the head is a
// version of this document, not an outsider's write". Compared by item
// identity, which is the only comparison a CRDT offers: two texts that read
// the same are not the same document (seedDoc).
func (s *Server) containsVersion(ctx context.Context, doc *crdt.Doc, project, path, sha, win string) bool {
	v := s.roomStateForProof(ctx, project, path, sha, win)
	return v != nil && knows(doc.EncodeStateAsUpdate(), v)
}

/*
adoptClaimedState moves a live room from from to to — exactly what the
current version sha holds — and binds the moved document to that version.

The move is made on a scratch copy of the room's document and claimed before
anything reaches the room: if another process bound the version first, its
state is what the room must converge on, and it is adopted only when merging
it into the room still spells to. An independent history that merely spells
the same bytes merges into the text twice, so it is refused, and the caller
must leave the room on its prior base. Reports whether it adopted the version.
*/
func (s *Server) adoptClaimedState(ctx context.Context, room string, doc *crdt.Doc, from, to, sha string, final bool) bool {
	project, path, _ := strings.Cut(room, "/")
	if sha == "" || textBlob(to) != sha {
		return false
	}
	original := doc.EncodeStateAsUpdate()
	scratch, ok := docFrom(original)
	if !ok {
		return false
	}
	txt := scratch.GetText("body")
	if txt.ToString() != from {
		return false
	}
	if from != to {
		splice(scratch, txt, from, to)
	}
	_, fi, found, err := s.roomFileInfo(ctx, room)
	if err != nil || !found || fi.Blob != sha {
		return false
	}
	claimed, err := s.claimVersion(ctx, project, path, sha, fileWin(fi, path), scratch.EncodeStateAsUpdate())
	if err != nil {
		log.Printf("bdrive: binding room state %s: %v", room, err)
		return false
	}
	probe, ok := docFrom(original)
	if !ok || probe.ApplyUpdate(claimed) != nil || probe.GetText("body").ToString() != to {
		return false
	}
	if cur, _, held := s.rooms().get(room); !held || cur != doc {
		return false
	}
	delta, err := crdt.DiffUpdateV1(claimed, doc.StateVector())
	if err != nil {
		return false
	}
	if err := crdt.ApplyUpdateV1(doc, delta, moveDocOrigin); err != nil {
		return false
	}
	if !final {
		// Applied outside Apply, so this process's sockets get it by
		// broadcast; the relay forwards moveDocOrigin itself.
		_ = s.ydocs().BroadcastUpdate(ctx, room, delta)
	}
	s.rooms().rebase(room, sha)
	return true
}

/*
seedUnbound decides how a room opens on a committed version (sha, win) no
room has bound, after a newer-or-equal head was ruled out. A process that
does not hold the room's lease must not bind it: the holder's live document
is what the version has to converge with, and a seed of its own would be a
second history spelling the same text. So it adopts the holder's document
when the holder already spells this version, and otherwise refuses with
errRoomElsewhere, which the editor retries: by then the holder has bound the
version, or its lease has passed to a process that binds it itself. Reports
whether doc was seeded.
*/
func (s *Server) seedUnbound(ctx context.Context, room string, doc *crdt.Doc, text, sha, win string) (bool, error) {
	if s.collabRelay == nil || s.holdLease(ctx, room) {
		return false, nil
	}
	resp, handled, _ := s.tryRemoteYCollabRPC(ctx, room, collabRPCReq{Op: "peek"}, time.Second)
	// Not resp.SHA: a holder whose text already spelled this version before
	// it was committed elsewhere still reports its old base.
	if handled && resp.Status == http.StatusOK && resp.Text == text && len(resp.Update) > 0 {
		_, path, _ := strings.Cut(room, "/")
		_, fi, found, err := s.roomFileInfo(ctx, room)
		if err == nil && found && fi.Blob == sha && fileWin(fi, path) == win && replayInto(doc, resp.Update, text) {
			s.rooms().rebase(room, sha)
			return true, nil
		}
	}
	return false, errRoomElsewhere
}
