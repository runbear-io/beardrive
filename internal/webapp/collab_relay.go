package webapp

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/reearth/ygo/cluster"
	redisrelay "github.com/reearth/ygo/cluster/redis"
	"github.com/reearth/ygo/crdt"
	ygows "github.com/reearth/ygo/provider/websocket"
)

/* Co-editing across hub processes.

   Each process holds its own copy of a room's document; the relay carries
   every update between them, so two people on two instances edit one
   document. ygo ships the relay (cluster/redis); what is ours is the
   bootstrap it does not do — a process that opens a room mid-session
   builds it from the state the writer last stored (ydoc/<sha>, at most
   one snapshot interval old) and the Streams tier replays the retained
   window on top, which is what makes a late joiner converge rather than
   hold a second history of the same text.

   Streams, never pub/sub: pub/sub is at-most-once, and one lost update
   parks every later edit from that client on the receiving process until
   the room is reloaded. */

// CollabConfig is how co-editing crosses processes.
type CollabConfig struct {
	// Redis is the Redis that relays document updates between hub processes:
	// "host:port" or a redis:// URL. Empty means one process holds each
	// document and another refuses the room, so the browser's retry lands
	// it on the one that does (lease.go). Required once a hub runs as more
	// than one process.
	Redis string
	// LegacyHistory mirrors committed updates for older hubs during a
	// rolling upgrade. Turn it off after the last old writer drains.
	LegacyHistory bool
	// HistoryReadLimit bounds encoded state loaded on a cold open, in bytes.
	// Zero selects 64 MiB. The limit never prevents saving the current file.
	HistoryReadLimit int
}

// How long the relay keeps a room's updates. The retained window is what a
// process opening the room mid-session replays on top of the last stored
// state (ydoc/<sha>), so it has to outlast the gap between two snapshots
// that actually landed — a failed write retried with backoff, a lease holder
// that died and must expire (leaseTTL) before another process writes, an
// idle room (collabRoomIdleTimeout). ygo's 60s default is shorter than
// several of those together; a gap past the window is typing no later
// joiner can see. Vars so a test can shorten them.
var (
	collabStreamRetention       = 30 * time.Minute
	collabStreamMaxLen    int64 = 32768
)

// ConnectCollab attaches the configured relay. Called at startup, before
// any room exists, so a Redis that cannot be reached fails the start
// instead of silently leaving every process alone with its own copy.
func (s *Server) ConnectCollab(ctx context.Context) error {
	if s.Collab.Redis == "" {
		s.startRoomStateGC()
		return nil
	}
	addr := s.Collab.Redis
	if !strings.Contains(addr, "://") {
		addr = "redis://" + addr
	}
	opt, err := goredis.ParseURL(addr)
	if err != nil {
		return errors.New("collab redis: invalid URL")
	}
	client := goredis.NewClient(opt)
	if err := client.Ping(ctx).Err(); err != nil {
		return fmt.Errorf("collab redis %s: %w", opt.Addr, err)
	}
	relay, err := redisrelay.New(client, redisrelay.Config{
		Transport:       redisrelay.Streams,
		ChannelPrefix:   "bdrive:collab:",
		StreamPrefix:    "bdrive:collab:stream:",
		StreamRetention: collabStreamRetention,
		StreamMaxLen:    collabStreamMaxLen,
	})
	if err != nil {
		return fmt.Errorf("collab redis: %w", err)
	}
	s.collabRedis = client
	s.startFlushListener(client)
	if err := s.useCollabRelay(relay); err != nil {
		return err
	}
	s.startRoomStateGC()
	return nil
}

func (s *Server) useCollabRelay(r cluster.Relay) error {
	if err := s.ydocs().AttachRelay(r); err != nil {
		return err
	}
	s.collabRelay = r
	return nil
}

const (
	flushReqChannelPrefix  = "bdrive:collab:flush:"
	flushDoneChannelPrefix = "bdrive:collab:flushed:"
	flushClaimKeyPrefix    = "bdrive:collab:rpc:claim:"
	collabRPCMaxBytes      = 4 << 20
	collabRPCClaimTTL      = 30 * time.Second
)

func (s *Server) claimCollabRPC(ctx context.Context, reqID, owner string) (bool, error) {
	claimCtx, cancel := context.WithTimeout(ctx, collabRPCAckTimeout)
	defer cancel()
	return s.collabRedis.SetNX(claimCtx, flushClaimKeyPrefix+reqID, owner, collabRPCClaimTTL).Result()
}

var (
	collabRPCAckTimeout  = 300 * time.Millisecond
	collabRPCPeekTimeout = 500 * time.Millisecond
)

type collabRPCReq struct {
	ReqID          string   `json:"req_id"`
	Op             string   `json:"op"` // "peek", "sync", "flush", or "fold"
	Room           string   `json:"room"`
	Path           string   `json:"path,omitempty"`
	Writer         User     `json:"writer,omitempty"`
	Update         []byte   `json:"update,omitempty"`
	Base           string   `json:"base,omitempty"`
	BaseText       *string  `json:"base_text,omitempty"`
	Text           *string  `json:"text,omitempty"`
	PriorSent      []string `json:"prior_sent,omitempty"`
	State          []byte   `json:"state,omitempty"`
	ConfirmShrink  bool     `json:"confirm_shrink,omitempty"`
	ConfirmText    string   `json:"confirm_text,omitempty"`
	ParkOnConflict bool     `json:"park_on_conflict,omitempty"`
	SHA            string   `json:"sha,omitempty"`
}

type collabRPCResp struct {
	ReqID       string    `json:"req_id"`
	Kind        string    `json:"kind"` // "ack", "result", "miss"
	Status      int       `json:"status,omitempty"`
	ErrBody     []byte    `json:"err_body,omitempty"`
	ContentType string    `json:"content_type,omitempty"`
	SHA         string    `json:"sha,omitempty"`
	Text        string    `json:"text,omitempty"`
	Update      []byte    `json:"update,omitempty"`
	Merged      bool      `json:"merged,omitempty"`
	Folded      bool      `json:"folded,omitempty"`
	Parked      string    `json:"parked,omitempty"`
	Receipt     string    `json:"receipt,omitempty"`
	File        *FileInfo `json:"file,omitempty"`
}

func newCollabReqID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (s *Server) startFlushListener(client *goredis.Client) {
	bg := s.collabContext()
	// Subscribe to an inert per-node control channel so PubSub enters active mode
	// before dynamic lease-scoped room channels are subscribed/unsubscribed.
	ctl := flushReqChannelPrefix + "__ctl__:" + s.nodeID()
	sub := client.Subscribe(bg, ctl)
	_, _ = sub.Receive(bg)

	s.collabFlushMu.Lock()
	s.collabFlushSub = sub
	s.collabFlushRooms = map[string]bool{}
	s.collabFlushMu.Unlock()

	ch := sub.Channel()
	done := make(chan struct{})
	s.collabFlushStop = func() {
		s.collabFlushMu.Lock()
		s.collabFlushSub = nil
		s.collabFlushRooms = nil
		s.collabFlushMu.Unlock()
		_ = sub.Close()
		<-done
	}
	go func() {
		defer close(done)
		for {
			select {
			case <-bg.Done():
				_ = sub.Close()
				return
			case msg, ok := <-ch:
				if !ok {
					return
				}
				room := strings.TrimPrefix(msg.Channel, flushReqChannelPrefix)
				if room == "" || strings.HasPrefix(room, "__ctl__:") {
					continue
				}
				var req collabRPCReq
				if err := json.Unmarshal([]byte(msg.Payload), &req); err != nil || req.ReqID == "" {
					continue
				}
				s.bgWG.Add(1)
				go func(room string, req collabRPCReq) {
					defer s.bgWG.Done()
					s.handleCollabRPC(bg, room, req)
				}(room, req)
			}
		}
	}()
}

// setFlushSub dynamically subscribes to or unsubscribes from bdrive:collab:flush:<room>
// when this instance acquires or releases a room's lease. Callers hold r.leaseMu
// (strict lock order: r.leaseMu -> s.collabFlushMu; never acquire r.leaseMu inside collabFlushMu).
func (s *Server) setFlushSub(room string, on bool) {
	s.collabFlushMu.Lock()
	defer s.collabFlushMu.Unlock()
	if s.collabFlushSub == nil {
		return
	}
	if on {
		if s.collabFlushRooms[room] {
			return
		}
		ctx, cancel := context.WithTimeout(s.collabContext(), 2*time.Second)
		defer cancel()
		if err := s.collabFlushSub.Subscribe(ctx, flushReqChannelPrefix+room); err == nil {
			s.collabFlushRooms[room] = true
		}
		return
	}
	if !s.collabFlushRooms[room] {
		return
	}
	delete(s.collabFlushRooms, room)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = s.collabFlushSub.Unsubscribe(ctx, flushReqChannelPrefix+room)
}

func (s *Server) publishCollabRPCResp(ctx context.Context, reqID string, resp collabRPCResp) {
	if s.collabRedis == nil || reqID == "" {
		return
	}
	resp.ReqID = reqID
	b, _ := json.Marshal(resp)
	pubCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = s.collabRedis.Publish(pubCtx, flushDoneChannelPrefix+reqID, string(b)).Err()
}

func (s *Server) handleCollabRPC(bg context.Context, room string, req collabRPCReq) {
	if bg.Err() != nil {
		return
	}
	if !s.holdsLease(room) {
		s.publishCollabRPCResp(bg, req.ReqID, collabRPCResp{Kind: "miss"})
		return
	}
	leave := s.rooms().enter(room)
	_, _, held := s.rooms().get(room)
	if !held || !s.holdsLease(room) {
		leave()
		s.publishCollabRPCResp(bg, req.ReqID, collabRPCResp{Kind: "miss"})
		return
	}
	defer leave()

	if req.Op == "sync" && s.collabRedis != nil {
		won, cerr := s.claimCollabRPC(bg, req.ReqID, "remote")
		if cerr != nil || !won {
			s.publishCollabRPCResp(bg, req.ReqID, collabRPCResp{Kind: "miss"})
			return
		}
	}

	s.publishCollabRPCResp(bg, req.ReqID, collabRPCResp{Kind: "ack"})

	switch req.Op {
	case "peek":
		var peekUpdate []byte
		var peekText string
		err := s.ydocs().Apply(bg, room, func(doc *crdt.Doc, _ func(func(*crdt.Transaction))) {
			peekUpdate, peekText = doc.EncodeStateAsUpdate(), doc.GetText("body").ToString()
		})
		if err != nil && !errors.Is(err, ygows.ErrNoChanges) {
			s.publishCollabRPCResp(bg, req.ReqID, collabRPCResp{Kind: "miss"})
			return
		}
		s.publishCollabRPCResp(bg, req.ReqID, collabRPCResp{
			Kind:   "result",
			Status: http.StatusOK,
			SHA:    s.rooms().base(room),
			Text:   peekText,
			Update: peekUpdate,
		})

	case "sync":
		project, path, _ := strings.Cut(room, "/")
		if req.Path != "" {
			path = req.Path
		}
		baseText := ""
		if req.BaseText != nil {
			baseText = *req.BaseText
		} else if len(req.Update) == 0 && req.Text != nil && req.Base != "" {
			got, ok := s.blobText(bg, project, req.Base)
			if !ok || len(got) > maxSeedBytes {
				body, _ := json.Marshal(map[string]any{
					"error": "the base version cannot be read", "sha": s.rooms().base(room), "path": path,
				})
				s.publishCollabRPCResp(bg, req.ReqID, collabRPCResp{
					Kind: "result", Status: http.StatusConflict, ErrBody: body, ContentType: "application/json",
				})
				return
			}
			baseText = got
		}
		out := s.applyYCollabSyncToDoc(bg, room, project, path, req.Writer, req.Update, req.Base, baseText, req.Text, req.PriorSent, req.ConfirmShrink, req.ParkOnConflict)
		if out.miss {
			s.publishCollabRPCResp(bg, req.ReqID, collabRPCResp{Kind: "miss"})
			return
		}
		if out.status != 0 {
			s.publishCollabRPCResp(bg, req.ReqID, collabRPCResp{
				Kind:        "result",
				Status:      out.status,
				ErrBody:     out.errBody,
				ContentType: out.contentType,
				SHA:         out.sha,
				Text:        out.text,
				Parked:      out.parked,
				Receipt:     out.receipt,
			})
			return
		}
		s.rooms().writer(room, req.Writer)
		if req.ConfirmShrink {
			s.rooms().confirmShrink(room, out.text)
		}
		s.rooms().setFlushWanted(room, 2*time.Second)
		s.rooms().cancelPending(room)

		sha := ""
		durableText := ""
		haveDurable := false
		if s.apiMux != nil {
			var fail *snapFailure
			sha, durableText, haveDurable, fail = s.syncDurableLockedHolder(bg, room, out.text, out.synced)
			if fail != nil {
				s.publishCollabRPCResp(bg, req.ReqID, collabRPCResp{
					Kind:        "result",
					Status:      fail.code,
					ErrBody:     fail.body,
					ContentType: "application/json",
				})
				return
			}
		}
		if testAfterSyncDurableHook != nil {
			testAfterSyncDurableHook(room)
		}
		finalText := out.text
		if haveDurable {
			finalText = durableText
		} else if doc, _, ok := s.rooms().get(room); ok {
			if t, rok := replayed(doc.EncodeStateAsUpdate()); rok {
				finalText = t
			}
		}
		if sha == "" {
			sha = s.rooms().base(room)
		}
		var filePtr *FileInfo
		receipt := ""
		if sha != "" {
			if _, v, verr := s.projectVolume(project); verr == nil && v != nil {
				if fi, ok := s.headFile(bg, v, path); ok && fi.Blob == sha {
					receipt = fileReceipt(fi)
					fiCopy := fi
					filePtr = &fiCopy
				}
			}
		}
		s.publishCollabRPCResp(bg, req.ReqID, collabRPCResp{
			Kind:    "result",
			Status:  http.StatusOK,
			SHA:     sha,
			Text:    finalText,
			Update:  out.synced,
			Merged:  out.merged,
			Receipt: receipt,
			File:    filePtr,
		})

	case "flush":
		if req.Writer.Email != "" {
			s.rooms().writer(room, req.Writer)
		}
		if req.ConfirmShrink && req.ConfirmText != "" {
			s.rooms().confirmShrink(room, req.ConfirmText)
		}
		if len(req.State) > 0 {
			if doc, _, ok := s.rooms().get(room); ok {
				if !knows(doc.EncodeStateAsUpdate(), req.State) {
					if err := crdt.ApplyUpdateV1(doc, req.State, ycollabSyncOrigin); err == nil {
						_ = s.ydocs().BroadcastUpdate(bg, room, req.State)
					}
				}
			}
		}
		s.rooms().setFlushWanted(room, 2*time.Second)
		s.rooms().cancelPending(room)
		sha, dText, confirmed, fail := s.snapshotWithProof(bg, room, false)
		if fail != nil && !fail.elsewhere {
			s.publishCollabRPCResp(bg, req.ReqID, collabRPCResp{
				Kind:        "result",
				Status:      fail.code,
				ErrBody:     fail.body,
				ContentType: "application/json",
			})
			return
		}
		if confirmed && sha != "" {
			s.publishCollabRPCResp(bg, req.ReqID, collabRPCResp{
				Kind:   "result",
				Status: http.StatusOK,
				SHA:    sha,
				Text:   dText,
			})
			return
		}
		s.publishCollabRPCResp(bg, req.ReqID, collabRPCResp{Kind: "miss"})

	case "fold":
		project, path, _ := strings.Cut(room, "/")
		if req.Path != "" {
			path = req.Path
		}
		folded := s.foldIntoRoomLocal(bg, project, path, req.SHA)
		s.publishCollabRPCResp(bg, req.ReqID, collabRPCResp{
			Kind:   "result",
			Status: http.StatusOK,
			Folded: folded,
		})
	}
}

func (s *Server) tryRemoteFoldRPC(ctx context.Context, project, path, sha string) (folded bool, handled bool) {
	room := project + "/" + path
	resp, handled, _ := s.tryRemoteYCollabRPC(ctx, room, collabRPCReq{
		Op:   "fold",
		Path: path,
		SHA:  sha,
	}, 5*time.Second)
	if !handled {
		return false, false
	}
	return resp.Folded, true
}

// subscribeCollabReply subscribes to bdrive:collab:flushed:<reqID> and waits for Redis
// SUBSCRIBE confirmation BEFORE returning, eliminating publish-before-subscribe races.
func (s *Server) subscribeCollabReply(ctx context.Context, reqID string) (<-chan collabRPCResp, func(), bool) {
	if s.collabRedis == nil || reqID == "" {
		return nil, func() {}, false
	}
	sub := s.collabRedis.Subscribe(ctx, flushDoneChannelPrefix+reqID)
	subCtx, cancelSub := context.WithTimeout(ctx, collabRPCAckTimeout)
	defer cancelSub()
	if _, err := sub.Receive(subCtx); err != nil {
		_ = sub.Close()
		return nil, func() {}, false
	}
	out := make(chan collabRPCResp, 8)
	done := make(chan struct{})
	stop := func() {
		_ = sub.Close()
		<-done
	}
	go func() {
		defer close(done)
		ch := sub.Channel()
		for {
			select {
			case <-ctx.Done():
				return
			case msg, ok := <-ch:
				if !ok {
					return
				}
				var resp collabRPCResp
				if json.Unmarshal([]byte(msg.Payload), &resp) == nil && resp.ReqID == reqID {
					select {
					case out <- resp:
					default:
					}
				}
			}
		}
	}()
	return out, stop, true
}

func (s *Server) tryRemoteYCollabRPC(ctx context.Context, room string, req collabRPCReq, totalWait time.Duration) (resp collabRPCResp, handled bool, acked bool) {
	if s.collabRedis == nil {
		return collabRPCResp{}, false, false
	}
	req.ReqID = newCollabReqID()
	req.Room = room
	payload, err := json.Marshal(req)
	if err != nil || len(payload) > collabRPCMaxBytes {
		return collabRPCResp{}, false, false
	}

	rpcCtx, cancelRPC := context.WithTimeout(ctx, totalWait)
	defer cancelRPC()
	replyCh, stopSub, ok := s.subscribeCollabReply(rpcCtx, req.ReqID)
	if !ok {
		return collabRPCResp{}, false, false
	}
	defer stopSub()

	tryClaimLocal := func() (fallback bool, remoteClaimed bool) {
		if req.Op != "sync" {
			return true, false
		}
		won, cerr := s.claimCollabRPC(ctx, req.ReqID, "local")
		if cerr != nil {
			return false, false
		}
		if won {
			return true, false
		}
		return false, true
	}

	n, err := s.collabRedis.Publish(rpcCtx, flushReqChannelPrefix+room, string(payload)).Result()
	if err != nil {
		// PUBLISH may have reached a subscriber before the response failed/timed out.
		if fb, _ := tryClaimLocal(); fb {
			return collabRPCResp{}, false, false
		}
		return collabRPCResp{}, false, true
	}
	if n == 0 {
		return collabRPCResp{}, false, false
	}

	ackTimer := time.NewTimer(collabRPCAckTimeout)
	defer ackTimer.Stop()

	for {
		var ackC <-chan time.Time
		if !acked {
			ackC = ackTimer.C
		}
		select {
		case <-rpcCtx.Done():
			if acked || req.Op != "sync" {
				return collabRPCResp{}, false, acked
			}
			if fb, _ := tryClaimLocal(); fb {
				return collabRPCResp{}, false, false
			}
			return collabRPCResp{}, false, true
		case <-ackC:
			if fb, _ := tryClaimLocal(); fb {
				return collabRPCResp{}, false, false
			}
			return collabRPCResp{}, false, true
		case r := <-replyCh:
			switch r.Kind {
			case "ack":
				acked = true
			case "miss":
				fb, remoteClaimed := tryClaimLocal()
				if fb {
					return collabRPCResp{}, false, false
				}
				if remoteClaimed {
					// Another subscriber already claimed remote execution during lease handoff;
					// wait for its result rather than falling back locally or aborting early.
					acked = true
					continue
				}
				return collabRPCResp{}, false, true
			case "result":
				return r, true, true
			}
		}
	}
}
