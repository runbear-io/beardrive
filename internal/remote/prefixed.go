package remote

import (
	"context"
	"fmt"
	"io"
	"path"
	"strings"
	"time"
)

// Prefixed namespaces a backend under prefix: every key is stored at
// <prefix>/<key>. Used by the web server to host many projects in one
// storage root. Closing the returned backend does not close the underlying
// one (it is shared across prefixes).
//
// Only optional capabilities actually implemented by be are exposed on the
// returned wrapper, so type assertions never succeed against unsupported stores.
func Prefixed(be Backend, prefix string) Backend {
	prefix = strings.Trim(prefix, "/")
	p := &prefixed{be: be, prefix: prefix}
	signer, signs := be.(PutSigner)
	statter, hasStat := be.(ObjectStatter)
	vmod, hasVMod := be.(VersionedModGetter)
	var ps *pSigner
	var pst *pStat
	var pvm *pVMod
	if signs {
		ps = &pSigner{p: p, signer: signer}
	}
	if hasStat {
		pst = &pStat{p: p, statter: statter}
	}
	if hasVMod {
		pvm = &pVMod{p: p, vmod: vmod}
	}
	if meta, ok := be.(VersionedMetaBackend); ok {
		pc := &pCond{p: p, cond: meta}
		pr := &pRange{p: p, rg: meta}
		pv := &pVRange{p: p, vrg: meta}
		pm := &pMeta{p: p, meta: meta}
		metaMask := 0
		if signs {
			metaMask |= 4
		}
		if hasStat {
			metaMask |= 2
		}
		if hasVMod {
			metaMask |= 1
		}
		switch metaMask {
		case 0:
			return struct {
				*prefixed
				*pCond
				*pRange
				*pVRange
				*pMeta
			}{p, pc, pr, pv, pm}
		case 1:
			return struct {
				*prefixed
				*pCond
				*pRange
				*pVRange
				*pMeta
				*pVMod
			}{p, pc, pr, pv, pm, pvm}
		case 2:
			return struct {
				*prefixed
				*pCond
				*pRange
				*pVRange
				*pMeta
				*pStat
			}{p, pc, pr, pv, pm, pst}
		case 3:
			return struct {
				*prefixed
				*pCond
				*pRange
				*pVRange
				*pMeta
				*pStat
				*pVMod
			}{p, pc, pr, pv, pm, pst, pvm}
		case 4:
			return struct {
				*prefixed
				*pSigner
				*pCond
				*pRange
				*pVRange
				*pMeta
			}{p, ps, pc, pr, pv, pm}
		case 5:
			return struct {
				*prefixed
				*pSigner
				*pCond
				*pRange
				*pVRange
				*pMeta
				*pVMod
			}{p, ps, pc, pr, pv, pm, pvm}
		case 6:
			return struct {
				*prefixed
				*pSigner
				*pCond
				*pRange
				*pVRange
				*pMeta
				*pStat
			}{p, ps, pc, pr, pv, pm, pst}
		default: // 7
			return struct {
				*prefixed
				*pSigner
				*pCond
				*pRange
				*pVRange
				*pMeta
				*pStat
				*pVMod
			}{p, ps, pc, pr, pv, pm, pst, pvm}
		}
	}
	cond, hasCond := be.(ConditionalPutter)
	rg, hasRange := be.(RangeGetter)
	vrg, hasVRange := be.(VersionedRangeGetter)
	var pc *pCond
	var pr *pRange
	var pv *pVRange
	if hasCond {
		pc = &pCond{p: p, cond: cond}
	}
	if hasRange {
		pr = &pRange{p: p, rg: rg}
	}
	if hasVRange {
		pv = &pVRange{p: p, vrg: vrg}
	}
	mask := 0
	if hasStat {
		mask |= 32
	}
	if hasVMod {
		mask |= 16
	}
	if signs {
		mask |= 8
	}
	if hasCond {
		mask |= 4
	}
	if hasRange {
		mask |= 2
	}
	if hasVRange {
		mask |= 1
	}
	switch mask {
	case 0:
		return p
	case 1:
		return struct {
			*prefixed
			*pVRange
		}{p, pv}
	case 2:
		return struct {
			*prefixed
			*pRange
		}{p, pr}
	case 3:
		return struct {
			*prefixed
			*pRange
			*pVRange
		}{p, pr, pv}
	case 4:
		return struct {
			*prefixed
			*pCond
		}{p, pc}
	case 5:
		return struct {
			*prefixed
			*pCond
			*pVRange
		}{p, pc, pv}
	case 6:
		return struct {
			*prefixed
			*pCond
			*pRange
		}{p, pc, pr}
	case 7:
		return struct {
			*prefixed
			*pCond
			*pRange
			*pVRange
		}{p, pc, pr, pv}
	case 8:
		return struct {
			*prefixed
			*pSigner
		}{p, ps}
	case 9:
		return struct {
			*prefixed
			*pSigner
			*pVRange
		}{p, ps, pv}
	case 10:
		return struct {
			*prefixed
			*pSigner
			*pRange
		}{p, ps, pr}
	case 11:
		return struct {
			*prefixed
			*pSigner
			*pRange
			*pVRange
		}{p, ps, pr, pv}
	case 12:
		return struct {
			*prefixed
			*pSigner
			*pCond
		}{p, ps, pc}
	case 13:
		return struct {
			*prefixed
			*pSigner
			*pCond
			*pVRange
		}{p, ps, pc, pv}
	case 14:
		return struct {
			*prefixed
			*pSigner
			*pCond
			*pRange
		}{p, ps, pc, pr}
	case 15:
		return struct {
			*prefixed
			*pSigner
			*pCond
			*pRange
			*pVRange
		}{p, ps, pc, pr, pv}
	case 16:
		return struct {
			*prefixed
			*pVMod
		}{p, pvm}
	case 17:
		return struct {
			*prefixed
			*pVMod
			*pVRange
		}{p, pvm, pv}
	case 18:
		return struct {
			*prefixed
			*pVMod
			*pRange
		}{p, pvm, pr}
	case 19:
		return struct {
			*prefixed
			*pVMod
			*pRange
			*pVRange
		}{p, pvm, pr, pv}
	case 20:
		return struct {
			*prefixed
			*pVMod
			*pCond
		}{p, pvm, pc}
	case 21:
		return struct {
			*prefixed
			*pVMod
			*pCond
			*pVRange
		}{p, pvm, pc, pv}
	case 22:
		return struct {
			*prefixed
			*pVMod
			*pCond
			*pRange
		}{p, pvm, pc, pr}
	case 23:
		return struct {
			*prefixed
			*pVMod
			*pCond
			*pRange
			*pVRange
		}{p, pvm, pc, pr, pv}
	case 24:
		return struct {
			*prefixed
			*pVMod
			*pSigner
		}{p, pvm, ps}
	case 25:
		return struct {
			*prefixed
			*pVMod
			*pSigner
			*pVRange
		}{p, pvm, ps, pv}
	case 26:
		return struct {
			*prefixed
			*pVMod
			*pSigner
			*pRange
		}{p, pvm, ps, pr}
	case 27:
		return struct {
			*prefixed
			*pVMod
			*pSigner
			*pRange
			*pVRange
		}{p, pvm, ps, pr, pv}
	case 28:
		return struct {
			*prefixed
			*pVMod
			*pSigner
			*pCond
		}{p, pvm, ps, pc}
	case 29:
		return struct {
			*prefixed
			*pVMod
			*pSigner
			*pCond
			*pVRange
		}{p, pvm, ps, pc, pv}
	case 30:
		return struct {
			*prefixed
			*pVMod
			*pSigner
			*pCond
			*pRange
		}{p, pvm, ps, pc, pr}
	case 31:
		return struct {
			*prefixed
			*pVMod
			*pSigner
			*pCond
			*pRange
			*pVRange
		}{p, pvm, ps, pc, pr, pv}
	case 32:
		return struct {
			*prefixed
			*pStat
		}{p, pst}
	case 33:
		return struct {
			*prefixed
			*pStat
			*pVRange
		}{p, pst, pv}
	case 34:
		return struct {
			*prefixed
			*pStat
			*pRange
		}{p, pst, pr}
	case 35:
		return struct {
			*prefixed
			*pStat
			*pRange
			*pVRange
		}{p, pst, pr, pv}
	case 36:
		return struct {
			*prefixed
			*pStat
			*pCond
		}{p, pst, pc}
	case 37:
		return struct {
			*prefixed
			*pStat
			*pCond
			*pVRange
		}{p, pst, pc, pv}
	case 38:
		return struct {
			*prefixed
			*pStat
			*pCond
			*pRange
		}{p, pst, pc, pr}
	case 39:
		return struct {
			*prefixed
			*pStat
			*pCond
			*pRange
			*pVRange
		}{p, pst, pc, pr, pv}
	case 40:
		return struct {
			*prefixed
			*pStat
			*pSigner
		}{p, pst, ps}
	case 41:
		return struct {
			*prefixed
			*pStat
			*pSigner
			*pVRange
		}{p, pst, ps, pv}
	case 42:
		return struct {
			*prefixed
			*pStat
			*pSigner
			*pRange
		}{p, pst, ps, pr}
	case 43:
		return struct {
			*prefixed
			*pStat
			*pSigner
			*pRange
			*pVRange
		}{p, pst, ps, pr, pv}
	case 44:
		return struct {
			*prefixed
			*pStat
			*pSigner
			*pCond
		}{p, pst, ps, pc}
	case 45:
		return struct {
			*prefixed
			*pStat
			*pSigner
			*pCond
			*pVRange
		}{p, pst, ps, pc, pv}
	case 46:
		return struct {
			*prefixed
			*pStat
			*pSigner
			*pCond
			*pRange
		}{p, pst, ps, pc, pr}
	case 47:
		return struct {
			*prefixed
			*pStat
			*pSigner
			*pCond
			*pRange
			*pVRange
		}{p, pst, ps, pc, pr, pv}
	case 48:
		return struct {
			*prefixed
			*pStat
			*pVMod
		}{p, pst, pvm}
	case 49:
		return struct {
			*prefixed
			*pStat
			*pVMod
			*pVRange
		}{p, pst, pvm, pv}
	case 50:
		return struct {
			*prefixed
			*pStat
			*pVMod
			*pRange
		}{p, pst, pvm, pr}
	case 51:
		return struct {
			*prefixed
			*pStat
			*pVMod
			*pRange
			*pVRange
		}{p, pst, pvm, pr, pv}
	case 52:
		return struct {
			*prefixed
			*pStat
			*pVMod
			*pCond
		}{p, pst, pvm, pc}
	case 53:
		return struct {
			*prefixed
			*pStat
			*pVMod
			*pCond
			*pVRange
		}{p, pst, pvm, pc, pv}
	case 54:
		return struct {
			*prefixed
			*pStat
			*pVMod
			*pCond
			*pRange
		}{p, pst, pvm, pc, pr}
	case 55:
		return struct {
			*prefixed
			*pStat
			*pVMod
			*pCond
			*pRange
			*pVRange
		}{p, pst, pvm, pc, pr, pv}
	case 56:
		return struct {
			*prefixed
			*pStat
			*pVMod
			*pSigner
		}{p, pst, pvm, ps}
	case 57:
		return struct {
			*prefixed
			*pStat
			*pVMod
			*pSigner
			*pVRange
		}{p, pst, pvm, ps, pv}
	case 58:
		return struct {
			*prefixed
			*pStat
			*pVMod
			*pSigner
			*pRange
		}{p, pst, pvm, ps, pr}
	case 59:
		return struct {
			*prefixed
			*pStat
			*pVMod
			*pSigner
			*pRange
			*pVRange
		}{p, pst, pvm, ps, pr, pv}
	case 60:
		return struct {
			*prefixed
			*pStat
			*pVMod
			*pSigner
			*pCond
		}{p, pst, pvm, ps, pc}
	case 61:
		return struct {
			*prefixed
			*pStat
			*pVMod
			*pSigner
			*pCond
			*pVRange
		}{p, pst, pvm, ps, pc, pv}
	case 62:
		return struct {
			*prefixed
			*pStat
			*pVMod
			*pSigner
			*pCond
			*pRange
		}{p, pst, pvm, ps, pc, pr}
	default: // 63
		return struct {
			*prefixed
			*pStat
			*pVMod
			*pSigner
			*pCond
			*pRange
			*pVRange
		}{p, pst, pvm, ps, pc, pr, pv}
	}
}

type prefixed struct {
	be     Backend
	prefix string
}

// safeKey reports whether a key stays inside the namespace once the storage
// normalizes it. This is the whole containment check: p.key is string
// concatenation, and S3, GCS and the filesystem all resolve ".." for
// themselves, so one such segment crosses into another project's prefix on
// every operation. Nothing is normalized here — a key is either already safe
// or refused, because rewriting it would silently retarget a caller's object.
// A trailing slash is kept: List takes a directory-ish prefix.
func safeKey(key string) bool {
	if key == "" {
		return true // the whole namespace: List("")
	}
	if strings.HasPrefix(key, "/") {
		return false
	}
	trimmed := strings.TrimSuffix(key, "/")
	// "." is Clean-stable, so the check below accepts it — and it is not a
	// key: filepath.Join collapses "<project>/." to the project DIRECTORY on
	// file://, while S3 and GCS store a literal object by that name. One key,
	// three meanings.
	if trimmed == "" || trimmed == "." || trimmed == ".." || strings.HasPrefix(trimmed, "../") {
		return false
	}
	return path.Clean(trimmed) == trimmed
}

func (p *prefixed) key(key string) (string, error) {
	if !safeKey(key) {
		return "", fmt.Errorf("invalid key %q", key)
	}
	return p.prefix + "/" + key, nil
}

func (p *prefixed) Put(ctx context.Context, key string, r io.Reader, size int64) error {
	k, err := p.key(key)
	if err != nil {
		return err
	}
	return p.be.Put(ctx, k, r, size)
}

func (p *prefixed) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	k, err := p.key(key)
	if err != nil {
		return nil, err
	}
	return p.be.Get(ctx, k)
}

func (p *prefixed) Exists(ctx context.Context, key string) (bool, error) {
	k, err := p.key(key)
	if err != nil {
		return false, err
	}
	return p.be.Exists(ctx, k)
}

func (p *prefixed) List(ctx context.Context, prefix string) ([]Object, error) {
	k, err := p.key(prefix)
	if err != nil {
		return nil, err
	}
	objs, err := p.be.List(ctx, k)
	if err != nil {
		return nil, err
	}
	strip := p.prefix + "/"
	out := make([]Object, 0, len(objs))
	for _, o := range objs {
		if !strings.HasPrefix(o.Key, strip) {
			continue
		}
		// The namespace has to survive the way out too: a stored key like
		// "<project>/../victim/x" passes the HasPrefix filter and comes back
		// looking in-project, and every caller feeds what List named straight
		// back to Get.
		rel := strings.TrimPrefix(o.Key, strip)
		if !safeKey(rel) {
			continue
		}
		out = append(out, Object{
			Key:              rel,
			Size:             o.Size,
			Modified:         o.Modified,
			Version:          o.Version,
			ImmutableVersion: o.ImmutableVersion,
			CRC32C:           o.CRC32C,
		})
	}
	return out, nil
}

func (p *prefixed) Close() error { return nil }

type pSigner struct {
	p      *prefixed
	signer PutSigner
}

func (s *pSigner) SignPut(ctx context.Context, key string, size int64, ttl time.Duration) (*SignedPut, error) {
	k, err := s.p.key(key)
	if err != nil {
		return nil, err
	}
	return s.signer.SignPut(ctx, k, size, ttl)
}

type pCond struct {
	p    *prefixed
	cond ConditionalPutter
}

func (c *pCond) GetVersioned(ctx context.Context, key string) (io.ReadCloser, Version, error) {
	k, err := c.p.key(key)
	if err != nil {
		return nil, VersionAbsent, err
	}
	return c.cond.GetVersioned(ctx, k)
}

func (c *pCond) PutIf(ctx context.Context, key string, r io.Reader, size int64, expect Version) (Version, error) {
	k, err := c.p.key(key)
	if err != nil {
		return VersionAbsent, err
	}
	return c.cond.PutIf(ctx, k, r, size, expect)
}

type pRange struct {
	p  *prefixed
	rg RangeGetter
}

func (r *pRange) GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	k, err := r.p.key(key)
	if err != nil {
		return nil, err
	}
	return r.rg.GetRange(ctx, k, offset, length)
}

type pVRange struct {
	p   *prefixed
	vrg VersionedRangeGetter
}

func (v *pVRange) GetVersionedRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, Version, error) {
	k, err := v.p.key(key)
	if err != nil {
		return nil, VersionAbsent, err
	}
	return v.vrg.GetVersionedRange(ctx, k, offset, length)
}

type pMeta struct {
	p    *prefixed
	meta VersionedMetaBackend
}

func (m *pMeta) PutVersioned(ctx context.Context, key string, r io.Reader, size int64) (Version, error) {
	k, err := m.p.key(key)
	if err != nil {
		return VersionAbsent, err
	}
	return m.meta.PutVersioned(ctx, k, r, size)
}

func (m *pMeta) GetVersionedWithMeta(ctx context.Context, key string) (io.ReadCloser, ObjectMeta, error) {
	k, err := m.p.key(key)
	if err != nil {
		return nil, ObjectMeta{}, err
	}
	return m.meta.GetVersionedWithMeta(ctx, k)
}

func (m *pMeta) PutIfWithMeta(ctx context.Context, key string, r io.Reader, size int64, expect Version, meta map[string]string) (ObjectMeta, error) {
	k, err := m.p.key(key)
	if err != nil {
		return ObjectMeta{}, err
	}
	return m.meta.PutIfWithMeta(ctx, k, r, size, expect, meta)
}

func (m *pMeta) GetVersionedRangeWithMeta(ctx context.Context, key string, offset, length int64) (io.ReadCloser, ObjectMeta, error) {
	k, err := m.p.key(key)
	if err != nil {
		return nil, ObjectMeta{}, err
	}
	return m.meta.GetVersionedRangeWithMeta(ctx, k, offset, length)
}

type pStat struct {
	p       *prefixed
	statter ObjectStatter
}

func (s *pStat) Stat(ctx context.Context, key string) (Object, bool, error) {
	k, err := s.p.key(key)
	if err != nil {
		return Object{}, false, err
	}
	o, ok, err := s.statter.Stat(ctx, k)
	if err != nil || !ok {
		return Object{}, false, err
	}
	o.Key = key
	return o, true, nil
}

type pVMod struct {
	p    *prefixed
	vmod VersionedModGetter
}

func (m *pVMod) GetVersionedWithMod(ctx context.Context, key string) (io.ReadCloser, Version, time.Time, error) {
	k, err := m.p.key(key)
	if err != nil {
		return nil, VersionAbsent, time.Time{}, err
	}
	return m.vmod.GetVersionedWithMod(ctx, k)
}
