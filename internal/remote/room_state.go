package remote

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"

	gcs "cloud.google.com/go/storage"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// Deleting is the one thing no Backend does: blobs and journals are retained
// forever, and a generic Delete on the interface would put that one call away
// from every object a hub stores. A co-editing room's stored Yjs state is the
// exception — staged under its digest before the write that binds it, so a
// write that never commits leaves it unreferenced — and DeleteRoomState is
// the only door, accepting nothing but one project's ydoc/state/ keys.

// ErrRoomStateDeleteUnsupported reports a backend that cannot delete objects;
// garbage collection of orphaned room state is then off for it.
var ErrRoomStateDeleteUnsupported = errors.New("remote: backend cannot delete room state")

var (
	// Mirrors webapp's projectIDRe, the authority on project ids; a change
	// there makes this refuse rather than reach outside one project.
	roomStateProjectRe = regexp.MustCompile(`^([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}|p-[0-9a-f]{8})$`)
	// A state's first object is ydoc/state/<sha256>; a state split into
	// chunks adds -1, -2, ... for the rest.
	roomStateKeyRe = regexp.MustCompile(`^ydoc/state/[0-9a-f]{64}(-[1-9][0-9]{0,8})?$`)
)

// roomStateDeleter is implemented by the storage backends Open returns.
// Deleting an object that is already gone succeeds.
type roomStateDeleter interface {
	deleteRoomState(ctx context.Context, key string) error
}

// DeleteRoomState deletes one stored room-state object, key, of project
// from root, the hub's unprefixed storage root. It refuses any other key or
// a project that is not a project id, and succeeds when the object is
// already gone.
func DeleteRoomState(ctx context.Context, root Backend, project, key string) error {
	if !roomStateProjectRe.MatchString(project) {
		return fmt.Errorf("remote: invalid project %q for room state", project)
	}
	if !roomStateKeyRe.MatchString(key) {
		return fmt.Errorf("remote: invalid room state key %q", key)
	}
	d, ok := root.(roomStateDeleter)
	if !ok {
		return ErrRoomStateDeleteUnsupported
	}
	return d.deleteRoomState(ctx, project+"/"+key)
}

func (b *localBackend) deleteRoomState(_ context.Context, key string) error {
	p, err := b.path(key)
	if err != nil {
		return err
	}
	fi, err := os.Lstat(p)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("remote: room state %q is not a regular file", key)
	}
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (b *gcsBackend) deleteRoomState(ctx context.Context, key string) error {
	err := b.bucket.Object(b.key(key)).Delete(ctx)
	if err != nil && !errors.Is(err, gcs.ErrObjectNotExist) {
		return err
	}
	return nil
}

func (b *s3Backend) deleteRoomState(ctx context.Context, key string) error {
	_, err := b.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(b.bucket),
		Key:    aws.String(b.key(key)),
	})
	if err = mapS3NotExist(err); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

var (
	_ roomStateDeleter = (*localBackend)(nil)
	_ roomStateDeleter = (*gcsBackend)(nil)
	_ roomStateDeleter = (*s3Backend)(nil)
)
