package daemon

import (
	"path/filepath"
	"strings"
	"time"

	"github.com/runbear-io/beardrive/internal/config"
	"github.com/runbear-io/beardrive/internal/store"
	"github.com/runbear-io/beardrive/internal/syncer"
)

func pruneVolumeBlobsSafely(volDir string, st *store.Store) {
	if st == nil {
		opened, err := store.Open(volDir)
		if err != nil {
			return
		}
		defer opened.Close()
		st = opened
	}
	unlock, err := st.TryLock()
	if err != nil || unlock == nil {
		return
	}
	defer unlock()
	_, _, _ = PruneVolumeBlobs(st, localBlobGCMinAge, false)
	_ = st.Checkpoint("TRUNCATE")
}

// PruneVolumeBlobs removes (or, with dryRun, only counts) the local copies of
// old versions in one volume store that active mounts already hold in their
// worktrees and the hub already holds. It preserves unpushed own ops (and
// their path histories), unmaterialized active mount needs, .bdriveignore
// winners, and blobs younger than minAge.
//
// Every question is asked about the blobs actually present in blobs/, read
// once: an empty directory costs one walk and no database reads. A store
// read that fails stops the pass rather than pruning without the protection
// it would have supplied.
// The caller must hold the volume flock.
func PruneVolumeBlobs(st *store.Store, minAge time.Duration, dryRun bool) (removed int, freed int64, err error) {
	inv, err := st.ScanBlobs()
	if err != nil {
		return 0, 0, err
	}
	if inv.Len() == 0 {
		return st.PruneBlobInventory(inv, "", nil, nil, minAge, dryRun)
	}

	// The lazy policy of every active mount of the volume. A blob is evictable
	// from the on-demand cache only when EVERY active mount treats its path as
	// lazy, so a worktree that syncs everything never has its content evicted.
	var mountPolicies []store.MountPolicy
	var lazyPolicies []config.Lazy
	allLazy := true
	mounts, err := config.LoadMounts()
	if err != nil {
		return 0, 0, err
	}
	syncSt, err := st.LoadSync()
	if err != nil {
		return 0, 0, err
	}
	readOnly, denied := syncSt.ReadOnly, syncSt.Denied
	volID := filepath.Base(st.Dir())
	for mountID, m := range mounts {
		resolvedVol := m.VolumeID
		if resolvedVol == "" {
			resolvedVol = mountID
		}
		if resolvedVol != volID {
			continue
		}
		if store.PausedMount(st.Dir(), mountID) {
			mountPolicies = append(mountPolicies, store.MountPolicy{
				MountID: mountID,
				Paused:  true,
			})
			continue
		}
		proj, ok, perr := config.LoadProject(m.Path)
		if perr != nil || !ok {
			allLazy = false
			mountPolicies = append(mountPolicies, store.MountPolicy{MountID: mountID})
			continue
		}
		if !proj.Lazy.Enabled {
			allLazy = false
		} else {
			lazyPolicies = append(lazyPolicies, proj.Lazy)
		}
		mp := store.MountPolicy{
			MountID:       mountID,
			LazyEnabled:   proj.Lazy.Enabled,
			LazyThreshold: proj.Lazy.Threshold,
			LazyPinned:    proj.Lazy.Pinned,
		}
		if filter, ferr := syncer.LoadFilter(m.Path, proj.Include); ferr == nil {
			lazy := proj.Lazy
			flt := filter
			mp.WantsPath = func(rel string, size int64) bool {
				if config.ReservedPath(rel) || flt.Skip(rel) {
					return false
				}
				for _, pre := range denied {
					if strings.HasPrefix(rel, pre) {
						return false
					}
				}
				return !lazy.Applies(rel, size)
			}
		}
		mountPolicies = append(mountPolicies, mp)
	}
	var ownDevice string
	if dev, err := config.LoadDevice(); err == nil {
		ownDevice = dev.ID
	}
	lazyCache := allLazy && len(lazyPolicies) > 0
	if !lazyCache && len(readOnly) == 0 {
		return st.PruneBlobInventory(inv, ownDevice, mountPolicies, nil, minAge, dryRun)
	}
	shas := inv.SHAs()
	winners, err := st.WinnersForBlobs(shas)
	if err != nil {
		return 0, 0, err
	}
	keep := make(map[string]bool)
	for rel, fs := range winners {
		if matchesAnyPrefix(rel, readOnly) && !matchesAnyPrefix(rel, denied) {
			keep[fs.Blob] = true
		}
	}
	if !lazyCache {
		return st.PruneBlobInventory(inv, ownDevice, mountPolicies, keep, minAge, dryRun)
	}

	// An on-demand blob belongs to the LRU only if *every* path using it
	// is lazy in every active mount. An eager alias disqualifies the blob.
	lazy := make(map[string]bool)
	for rel, fs := range winners {
		if allowed, seen := lazy[fs.Blob]; seen && !allowed {
			continue
		}
		lazy[fs.Blob] = rel != syncer.IgnoreFile
		for _, policy := range lazyPolicies {
			if !policy.Applies(rel, fs.Size) {
				lazy[fs.Blob] = false
				break
			}
		}
	}
	never, err := st.UnevictableBlobsAmong(shas, ownDevice, keep)
	if err != nil {
		return 0, 0, err
	}
	for sha, allowed := range lazy {
		if allowed {
			keep[sha] = true
		}
		if !allowed || never[sha] {
			delete(lazy, sha)
		}
	}
	removed, freed, err = st.PruneBlobInventory(inv, ownDevice, mountPolicies, keep, minAge, dryRun)
	if err != nil {
		return removed, freed, err
	}
	capBytes := lazyPolicies[0].CacheBytes()
	for _, p := range lazyPolicies[1:] {
		capBytes = min(capBytes, p.CacheBytes())
	}
	n, f, err := st.EvictLazyBlobs(lazy, capBytes, minAge, dryRun)
	return removed + n, freed + f, err
}

func matchesAnyPrefix(rel string, prefixes []string) bool {
	for _, pre := range prefixes {
		if pre != "" && strings.HasPrefix(rel, pre) {
			return true
		}
	}
	return false
}
