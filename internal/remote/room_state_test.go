package remote

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	gcs "cloud.google.com/go/storage"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"google.golang.org/api/option"
)

const (
	rsProject = "p-0123abcd"
	rsDigest  = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

func rsWrite(t *testing.T, root, rel, body string) string {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func rsExists(t *testing.T, p string) bool {
	t.Helper()
	_, err := os.Lstat(p)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return err == nil
}

func TestDeleteRoomStateLocal(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	be, err := newLocal(dir)
	if err != nil {
		t.Fatal(err)
	}
	first := rsWrite(t, dir, rsProject+"/ydoc/state/"+rsDigest, "state")
	chunk := rsWrite(t, dir, rsProject+"/ydoc/state/"+rsDigest+"-2", "chunk")
	legacy := rsWrite(t, dir, rsProject+"/ydoc/"+rsDigest, "legacy")
	other := rsWrite(t, dir, "p-99999999/ydoc/state/"+rsDigest, "other project")

	for _, key := range []string{"ydoc/state/" + rsDigest, "ydoc/state/" + rsDigest + "-2"} {
		if err := DeleteRoomState(ctx, be, rsProject, key); err != nil {
			t.Fatalf("delete %s: %v", key, err)
		}
		// Already gone is success: a GC pass may retry after a crash.
		if err := DeleteRoomState(ctx, be, rsProject, key); err != nil {
			t.Fatalf("delete missing %s: %v", key, err)
		}
	}
	if rsExists(t, first) || rsExists(t, chunk) {
		t.Fatal("room state survived deletion")
	}
	if !rsExists(t, legacy) || !rsExists(t, other) {
		t.Fatal("deleted an object outside the named project's room state")
	}
}

func TestDeleteRoomStateRefusesOtherTargets(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	be, err := newLocal(dir)
	if err != nil {
		t.Fatal(err)
	}
	state := "ydoc/state/" + rsDigest
	cases := []struct{ project, key string }{
		{"", state},
		{"..", state},
		{"p-0123abcd/..", state},
		{"P-0123ABCD", state},
		{"p-0123abcd/p-99999999", state},
		{"blobs", state},
		{rsProject, ""},
		{rsProject, "ydoc/" + rsDigest},
		{rsProject, "ydoc/head/notes.md"},
		{rsProject, "blobs/" + rsDigest},
		{rsProject, "journal/dev.jsonl"},
		{rsProject, "ydoc/state/" + strings.ToUpper(rsDigest)},
		{rsProject, "ydoc/state/" + rsDigest[:63]},
		{rsProject, "ydoc/state/" + rsDigest + "0"},
		{rsProject, state + "-0"},
		{rsProject, state + "-01"},
		{rsProject, state + "--1"},
		{rsProject, state + "-1/x"},
		{rsProject, state + "/"},
		{rsProject, "ydoc/state/../../blobs/" + rsDigest},
		{rsProject, "/ydoc/state/" + rsDigest},
	}
	for _, c := range cases {
		target := rsWrite(t, dir, "keep/"+strings.NewReplacer("/", "_", ".", "_").Replace(c.project+"|"+c.key), "x")
		if err := DeleteRoomState(ctx, be, c.project, c.key); err == nil {
			t.Errorf("DeleteRoomState(%q, %q) accepted", c.project, c.key)
		}
		if !rsExists(t, target) {
			t.Fatalf("refused call still removed %s", target)
		}
	}
}

func TestDeleteRoomStateLocalRefusesNonFiles(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	be, err := newLocal(dir)
	if err != nil {
		t.Fatal(err)
	}
	key := "ydoc/state/" + rsDigest

	// An empty directory at the key: os.Remove would take it.
	asDir := filepath.Join(dir, rsProject, "ydoc", "state", rsDigest)
	if err := os.MkdirAll(asDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := DeleteRoomState(ctx, be, rsProject, key); err == nil {
		t.Fatal("deleted a directory at a room state key")
	}
	if !rsExists(t, asDir) {
		t.Fatal("directory removed")
	}

	// A project directory planted as a symlink out of the root.
	outside := t.TempDir()
	victim := rsWrite(t, outside, "ydoc/state/"+rsDigest, "outside")
	if err := os.Symlink(outside, filepath.Join(dir, "p-aaaaaaaa")); err != nil {
		t.Fatal(err)
	}
	if err := DeleteRoomState(ctx, be, "p-aaaaaaaa", key); err == nil {
		t.Fatal("followed a symlink out of the storage root")
	}
	if !rsExists(t, victim) {
		t.Fatal("deleted a file outside the storage root")
	}
}

type rsNoDelete struct{ Backend }

func TestDeleteRoomStateUnsupported(t *testing.T) {
	be, err := newLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, root := range []Backend{rsNoDelete{be}, Prefixed(be, rsProject)} {
		err := DeleteRoomState(context.Background(), root, rsProject, "ydoc/state/"+rsDigest)
		if !errors.Is(err, ErrRoomStateDeleteUnsupported) {
			t.Fatalf("%T: got %v, want ErrRoomStateDeleteUnsupported", root, err)
		}
	}
}

// rsDeleteStub answers DELETE for a fixed set of object paths, 404s a
// missing one in the given body, and refuses the denied one.
type rsDeleteStub struct {
	mu       sync.Mutex
	present  map[string]bool
	deleted  []string
	denied   string
	notFound func(w http.ResponseWriter)
	denyBody func(w http.ResponseWriter)
	prefix   string
}

func (s *rsDeleteStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete || !strings.HasPrefix(r.URL.Path, s.prefix) {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	name := strings.TrimPrefix(r.URL.Path, s.prefix)
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case name == s.denied:
		s.denyBody(w)
	case s.present[name]:
		delete(s.present, name)
		s.deleted = append(s.deleted, name)
		w.WriteHeader(http.StatusNoContent)
	default:
		s.notFound(w)
	}
}

func rsCheckCloud(t *testing.T, be Backend, stub *rsDeleteStub, objPrefix string) {
	t.Helper()
	ctx := context.Background()
	state := "ydoc/state/" + rsDigest
	stub.present = map[string]bool{objPrefix + rsProject + "/" + state: true}
	stub.denied = objPrefix + rsProject + "/" + state + "-3"

	if err := DeleteRoomState(ctx, be, rsProject, state); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if err := DeleteRoomState(ctx, be, rsProject, state); err != nil {
		t.Fatalf("delete missing: %v", err)
	}
	if err := DeleteRoomState(ctx, be, rsProject, state+"-3"); err == nil {
		t.Fatal("a refused delete reported success")
	}
	if err := DeleteRoomState(ctx, be, rsProject, "blobs/"+rsDigest); err == nil {
		t.Fatal("accepted a blob key")
	}
	stub.mu.Lock()
	defer stub.mu.Unlock()
	if len(stub.deleted) != 1 || stub.deleted[0] != objPrefix+rsProject+"/"+state {
		t.Fatalf("deleted %v", stub.deleted)
	}
}

func TestDeleteRoomStateS3(t *testing.T) {
	xmlErr := func(status int, code string) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>` + code + `</Code><Message>x</Message></Error>`))
		}
	}
	stub := &rsDeleteStub{
		prefix:   "/b/",
		notFound: xmlErr(http.StatusNotFound, "NoSuchKey"),
		denyBody: xmlErr(http.StatusForbidden, "AccessDenied"),
	}
	ts := httptest.NewServer(stub)
	defer ts.Close()
	client := s3.New(s3.Options{
		Region:       "us-east-1",
		BaseEndpoint: aws.String(ts.URL),
		UsePathStyle: true,
		Credentials:  credentials.NewStaticCredentialsProvider("AK", "SK", ""),
	})
	rsCheckCloud(t, &s3Backend{client: client, bucket: "b", prefix: "root"}, stub, "root/")
}

func TestDeleteRoomStateGCS(t *testing.T) {
	jsonErr := func(status int) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"error":{"code":` + strconv.Itoa(status) + `,"message":"x"}}`))
		}
	}
	stub := &rsDeleteStub{
		prefix:   "/storage/v1/b/b/o/",
		notFound: jsonErr(http.StatusNotFound),
		denyBody: jsonErr(http.StatusForbidden),
	}
	ts := httptest.NewServer(stub)
	defer ts.Close()
	ctx := context.Background()
	client, err := gcs.NewClient(ctx, option.WithEndpoint(ts.URL+"/storage/v1/"), option.WithoutAuthentication(), option.WithHTTPClient(ts.Client()))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	rsCheckCloud(t, &gcsBackend{client: client, bucket: client.Bucket("b"), prefix: "root"}, stub, "root/")
}
