package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/runbear-io/beardrive/internal/config"
	"github.com/runbear-io/beardrive/internal/daemon"
	"github.com/runbear-io/beardrive/internal/remote"
	"github.com/runbear-io/beardrive/internal/store"
	"github.com/runbear-io/beardrive/internal/syncer"
)

// Lazy mode (on-demand files): `bdrive lazy`, `pin`, `unpin`, `cat`, `ls`, and
// the project view they share with `bdrive grep` and the local `bdrive mcp`.

// projectView is one project as this device sees it: the files its journals
// hold (syncer.Index) plus the working folder. Opening it never enrolls the
// folder, takes no lock and writes no state.
type projectView struct {
	root string
	proj config.Project
	sess *syncer.Session
	ix   *syncer.Index
}

// openView finds the project containing dir. withRemote attaches the hub so
// content that is not on this device can be fetched; offline still works for
// everything on disk or in the cache.
func openView(ctx context.Context, dir string, withRemote bool) (*projectView, error) {
	root, proj, err := findProject(dir)
	if err != nil {
		return nil, err
	}
	vdir, err := config.VolumeDir(proj.ID)
	if err != nil {
		return nil, err
	}
	if !dirExists(vdir) {
		return nil, fmt.Errorf("%s is not synced on this device yet (run `bdrive init` there to connect it)", root)
	}
	st, err := store.Open(vdir)
	if err != nil {
		return nil, err
	}
	dev, _ := config.LoadDevice()
	settings, _ := config.LoadSettings()
	sess := &syncer.Session{Folder: root, MountID: proj.ID, Store: st, Device: dev, Account: settings}
	if withRemote && proj.Remote != "" {
		if be, err := remote.Open(ctx, proj.Remote); err == nil {
			sess.Backend = be
		}
	}
	v := &projectView{root: root, proj: proj, sess: sess}
	return v, v.refresh()
}

func (v *projectView) refresh() error {
	ix, err := v.sess.LoadIndex()
	if err != nil {
		return err
	}
	v.ix = ix
	return nil
}

func (v *projectView) close() { closeSession(v.sess) }

// rel turns a user-supplied path (relative to the working directory, or
// absolute) into a project path. "" is the project root.
func (v *projectView) rel(arg string) (string, error) {
	abs, err := filepath.Abs(arg)
	if err != nil {
		return "", err
	}
	r, err := filepath.Rel(v.root, abs)
	if err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%s is outside the project at %s", arg, v.root)
	}
	if r == "." {
		return "", nil
	}
	return filepath.ToSlash(r), nil
}

// entry is one file of the view.
type entry struct {
	size   int64
	onDisk bool
	blob   string // the journaled version; "" for a new local file
	// tooLarge: over the download limit and not on this device
	// (Index.TooLarge — the real bytes where they are known).
	tooLarge bool
}

// files is every file of the project: the journal's, plus new local files
// not journaled yet. The disk wins for size, since it may hold an edit.
func (v *projectView) files() map[string]entry {
	out := make(map[string]entry, len(v.ix.Files))
	for rel, fs := range v.ix.Files {
		out[rel] = entry{size: fs.Size, blob: fs.Blob}
	}
	big, _ := v.ix.TooLarge()
	for _, rel := range big {
		e := out[rel]
		e.tooLarge = true
		out[rel] = e
	}
	var accepted string
	if sync, err := v.sess.Store.LoadSync(); err == nil {
		accepted = sync.IgnoreAccepted
	}
	if paths, err := syncer.SyncedFiles(v.root, v.proj.Include, accepted); err == nil {
		for _, rel := range paths {
			e := out[rel]
			e.onDisk = true
			if fi, err := os.Lstat(filepath.Join(v.root, filepath.FromSlash(rel))); err == nil {
				e.size = fi.Size()
			}
			out[rel] = e
		}
	}
	return out
}

// open returns rel's current bytes: disk, then cache, then hub.
func (v *projectView) open(ctx context.Context, rel string) (io.ReadCloser, syncer.Source, error) {
	return v.sess.Open(ctx, v.ix, rel)
}

// readAll reads rel whole (bounded) and returns its sha256.
func (v *projectView) readAll(ctx context.Context, rel string, max int64) ([]byte, string, syncer.Source, error) {
	rc, src, err := v.open(ctx, rel)
	if err != nil {
		return nil, "", "", err
	}
	defer rc.Close()
	b, err := io.ReadAll(io.LimitReader(rc, max+1))
	if err != nil {
		return nil, "", "", err
	}
	if int64(len(b)) > max {
		return nil, "", "", fmt.Errorf("%s is larger than %s", rel, humanBytes(max))
	}
	sum := sha256.Sum256(b)
	return b, hex.EncodeToString(sum[:]), src, nil
}

func lazyCmd() *cobra.Command {
	var threshold, cacheMax string
	c := &cobra.Command{
		Use:   "lazy [on|off] [folder]",
		Short: "Keep large files on the hub until they are read (on-demand files)",
		Long: `Lazy mode keeps large files on the hub instead of downloading them.

With lazy mode on, this device downloads only files at or under the size
threshold (64 KiB by default) and files inside pinned folders (bdrive pin).
Every other file stays on the hub: it is still part of the project, and its
name, size and history are on this device, but its content is fetched only
when something reads it — bdrive cat, bdrive grep, or the bdrive mcp tools —
and then kept in a local cache capped at --cache-max (2 GiB by default; the
least recently read files are evicted first, by bdrive gc and the daemon).

A lazy file that is not on disk is never treated as deleted. Files already on
disk stay on disk and keep syncing. The setting is per device and never syncs.
With no argument, prints the current setting.`,
		Example: `  bdrive lazy on                 # turn it on for this project
  bdrive lazy on --threshold 256KiB --cache-max 5GiB
  bdrive lazy off                # download everything again
  bdrive lazy                    # show the setting and what stays on the hub`,
		Args: cobra.MaximumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			mode := ""
			if len(args) > 0 {
				mode = args[0]
				args = args[1:]
			}
			if mode != "" && mode != "on" && mode != "off" {
				args, mode = append([]string{mode}, args...), ""
			}
			folder, err := absFolder(args)
			if err != nil {
				return err
			}
			root, proj, err := findProject(folder)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if mode != "" || threshold != "" || cacheMax != "" {
				if mode != "" {
					proj.Lazy.Enabled = mode == "on"
				}
				if threshold != "" {
					n, err := parseSize(threshold)
					if err != nil {
						return fmt.Errorf("--threshold: %w", err)
					}
					proj.Lazy.Threshold = n
				}
				if cacheMax != "" {
					n, err := parseSize(cacheMax)
					if err != nil {
						return fmt.Errorf("--cache-max: %w", err)
					}
					proj.Lazy.CacheMax = n
				}
				if _, err := config.SaveProject(root, proj); err != nil {
					return err
				}
				daemon.WakeSupervisor()
			}
			l := proj.Lazy
			if !l.Enabled {
				fmt.Fprintf(out, "lazy mode is off for %s: every file downloads\n", root)
				return nil
			}
			fmt.Fprintf(out, "lazy mode is on for %s\n", root)
			fmt.Fprintf(out, "  downloads: files up to %s", humanBytes(l.MaxBytes()))
			if len(l.Pinned) > 0 {
				fmt.Fprintf(out, ", and everything in %s", strings.Join(l.Pinned, ", "))
			}
			fmt.Fprintf(out, "\n  cache cap: %s\n", humanBytes(l.CacheBytes()))
			if v, err := openView(cmd.Context(), root, false); err == nil {
				n, b := v.ix.LazyCount()
				v.close()
				fmt.Fprintf(out, "  on the hub only: %s (%s) — read with bdrive cat, bdrive grep or bdrive mcp\n",
					plural(n, "file"), humanBytes(b))
			}
			return nil
		},
	}
	c.Flags().StringVar(&threshold, "threshold", "", "largest file that still downloads, e.g. 64KiB")
	c.Flags().StringVar(&cacheMax, "cache-max", "", "cap on the cache of files read on demand, e.g. 2GiB")
	return c
}

func pinCmd(pin bool) *cobra.Command {
	use, short := "pin [folder|file]...", "Keep folders or files downloaded in lazy mode (no argument: list the pins)"
	if !pin {
		use, short = "unpin <folder|file>...", "Let pinned folders or files go back to on-demand"
	}
	minArgs := 0 // bare `pin` lists the pins
	if !pin {
		minArgs = 1
	}
	return &cobra.Command{
		Use:   use,
		Short: short,
		Long: `pin keeps every file under a folder (or one file) on this device when lazy
mode is on, above the lazy size threshold too — use it for anything a tool
must open directly (a build, an editor, git) or that you need offline. A pin
does not lift the 100 MiB download limit: a pinned file over it stays on the
hub until bdrive open --allow-large. unpin undoes it: files already on disk
stay, and later versions are fetched on demand. A pin follows a rename of its
file or whole folder. With no argument, pin lists what is pinned, and names
any pin that matches no file in the project.`,
		Args: cobra.MinimumNArgs(minArgs),
		RunE: func(cmd *cobra.Command, args []string) error {
			cwd, err := os.Getwd()
			if err != nil {
				return err
			}
			root, proj, err := findProject(cwd)
			if err != nil {
				return err
			}
			if len(args) == 0 {
				if len(proj.Lazy.Pinned) == 0 {
					fmt.Fprintln(cmd.OutOrStdout(), "nothing is pinned (bdrive pin <folder|file> keeps it downloaded)")
				}
				dangling := map[string]bool{}
				if v, err := openView(cmd.Context(), root, false); err == nil {
					for _, p := range v.ix.DanglingPins(root) {
						dangling[p] = true
					}
					v.close()
				}
				for _, p := range proj.Lazy.Pinned {
					note := ""
					if dangling[p] {
						note = "  (matches no file in the project: renamed or deleted — bdrive unpin it, then pin the new path)"
					}
					fmt.Fprintln(cmd.OutOrStdout(), safeField(p, 400)+note)
				}
				return nil
			}
			v := &projectView{root: root}
			var named []string
			for _, a := range args {
				rel, err := v.rel(a)
				if err != nil {
					return err
				}
				if rel == "" {
					rel = "."
				}
				named = append(named, rel)
			}
			if proj, err = setPins(root, proj, named, pin); err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if !pin {
				fmt.Fprintf(out, "unpinned: %s\n", strings.Join(named, ", "))
			}
			fmt.Fprintf(out, "pinned: %s\n", pinList(proj.Lazy.Pinned))
			if !proj.Lazy.Enabled {
				fmt.Fprintln(out, "lazy mode is off, so every file downloads anyway (bdrive lazy on)")
			}
			return nil
		},
	}
}

// setPins pins (or unpins) project paths in the folder's config and wakes
// the daemon; `bdrive pin` and the Mac app's Keep on this Mac share it.
// Unpinning a path that is not itself pinned is an error.
func setPins(root string, proj config.Project, rels []string, pin bool) (config.Project, error) {
	pins := map[string]bool{}
	for _, p := range proj.Lazy.Pinned {
		pins[p] = true
	}
	for _, rel := range rels {
		if pin {
			pins[rel] = true
		} else if !pins[rel] {
			return proj, fmt.Errorf("%s is not pinned (pinned: %s)", rel, pinList(proj.Lazy.Pinned))
		} else {
			delete(pins, rel)
		}
	}
	proj.Lazy.Pinned = make([]string, 0, len(pins))
	for p := range pins {
		proj.Lazy.Pinned = append(proj.Lazy.Pinned, p)
	}
	sort.Strings(proj.Lazy.Pinned)
	if _, err := config.SaveProject(root, proj); err != nil {
		return proj, err
	}
	daemon.WakeSupervisor()
	return proj, nil
}

// pinList names the pins, or says there are none.
func pinList(pins []string) string {
	if len(pins) == 0 {
		return "nothing"
	}
	return strings.Join(pins, ", ")
}

// largeHint adds the CLI's override to a too-large error. The syncer's
// message names no command, since the Mac app shows it too.
func largeHint(err error, allowLarge bool) error {
	var tl *syncer.TooLargeError
	if !allowLarge && errors.As(err, &tl) { // never "run what you just ran"
		return fmt.Errorf("%s; `bdrive open --allow-large %s` downloads it anyway", safeField(err.Error(), 600), safeField(tl.Path, 400))
	}
	return err
}

// openFile hands a file to the OS's default app. A var so tests never launch
// one.
var openFile = func(path string) error { return openBrowser(path) }

func openCmd() *cobra.Command {
	var noLaunch, allowLarge bool
	c := &cobra.Command{
		Use:   "open <file>...",
		Short: "Put a file kept on the hub onto disk and open it",
		Long: `open downloads files lazy mode keeps on the hub, writes them into the
working folder, and opens each in its default app. From then on a file is an
ordinary synced file: teammates' updates land on it and your edits sync.
Opening a file does not count as an edit.

It writes the version this device last synced. If a teammate saved a newer
one since, the next sync brings it in (run bdrive sync first to start from
it). A file already on disk is just opened. --no-launch only puts the files
on disk (what an agent wants).

open takes files, not folders: to keep a folder on this device, bdrive pin
it.

No device downloads a file over 100 MiB on its own, pinned or not; open says
so, and --allow-large downloads it anyway.`,
		Example: `  bdrive open designs/hero.psd
  bdrive open --no-launch data/big.csv   # on disk, no app
  bdrive open --allow-large media/talk.mp4   # over the 100 MiB limit`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cwd, err := os.Getwd()
			if err != nil {
				return err
			}
			v, err := openView(cmd.Context(), cwd, true)
			if err != nil {
				return err
			}
			defer v.close()
			v.sess.AllowLarge = allowLarge
			out := cmd.OutOrStdout()
			var rels []string
			for _, a := range args {
				rel, err := v.rel(a)
				if err != nil {
					return err
				}
				if rel == "" {
					return fmt.Errorf("%s is the project folder, not a file", a)
				}
				// A file already here (synced or brand new) needs no download.
				fi, err := os.Stat(filepath.Join(v.root, filepath.FromSlash(rel)))
				if err == nil && fi.Mode().IsRegular() {
					if noLaunch {
						fmt.Fprintf(out, "%s is already on disk\n", safeField(rel, 400))
					}
					continue
				}
				if (err == nil && fi.IsDir()) || v.ix.HasFolder(rel) {
					return fmt.Errorf("%s is a folder; `bdrive pin %s` keeps every file in it on this device", safeField(rel, 400), safeField(rel, 400))
				}
				rels = append(rels, rel)
			}
			res, err := v.sess.Hydrate(cmd.Context(), rels)
			gone := map[string]bool{}
			for _, r := range res {
				switch r.State {
				case syncer.Hydrated:
					fmt.Fprintf(out, "downloaded %s\n", safeField(r.Path, 400))
				case syncer.LocalDiffers:
					fmt.Fprintf(out, "kept the local %s (it differs from the project's; the next sync records it as your edit)\n", safeField(r.Path, 400))
				case syncer.DeletedLocally:
					gone[r.Path] = true
					fmt.Fprintf(out, "%s was deleted on this device; the next sync records the delete, so it is not opened (bdrive restore brings a version back)\n", safeField(r.Path, 400))
				}
			}
			if err != nil {
				return largeHint(err, v.sess.AllowLarge)
			}
			if noLaunch {
				return nil
			}
			for _, a := range args {
				if rel, _ := v.rel(a); gone[rel] {
					continue
				}
				abs, _ := filepath.Abs(a)
				if err := openFile(abs); err != nil {
					return fmt.Errorf("open %s: %w", a, err)
				}
			}
			return nil
		},
	}
	c.Flags().BoolVar(&noLaunch, "no-launch", false, "only put the files on disk; do not open an app")
	c.Flags().BoolVar(&allowLarge, "allow-large", false, "download files over the 100 MiB limit too")
	return c
}

func freeCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "free <file|folder>...",
		Short: "Take downloaded files off disk; they stay on the hub (lazy mode)",
		Long: `free is the reverse of open: it removes the local copy of a synced file
so lazy mode keeps it on the hub again, and frees its disk space. Nothing is
deleted from the project and no teammate sees a change; bdrive cat reads it
and bdrive open brings it back. A folder frees each of its clean large files.

A file stays on disk, with the reason, when it has local changes, is not on
the hub yet, is pinned, or is at or under the lazy size threshold. Lazy mode
must be on (bdrive lazy on); otherwise sync would download it straight back.`,
		Example: `  bdrive free designs/hero.psd
  bdrive free media/            # every clean large file under media/`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cwd, err := os.Getwd()
			if err != nil {
				return err
			}
			v, err := openView(cmd.Context(), cwd, false)
			if err != nil {
				return err
			}
			defer v.close()
			named := map[string]bool{}
			var rels []string
			for _, a := range args {
				rel, err := v.rel(a)
				if err != nil {
					return err
				}
				named[rel] = true
				rels = append(rels, rel)
			}
			res, err := v.sess.Free(rels)
			out := cmd.OutOrStdout()
			var n, small, refused int
			var bytes int64
			for _, r := range res {
				switch {
				case r.Freed:
					n++
					bytes += r.Size
					fmt.Fprintf(out, "freed %s (%s)\n", safeField(r.Path, 400), humanBytes(r.Size))
				case r.Small && !named[r.Path]:
					small++
				default:
					if named[r.Path] {
						refused++
					}
					fmt.Fprintf(out, "kept %s: %s\n", safeField(r.Path, 400), r.Reason)
				}
			}
			if err != nil {
				return err
			}
			if small > 0 {
				fmt.Fprintf(out, "kept %s at or under the lazy threshold (small files always stay on disk)\n", plural(small, "small file"))
			}
			if n > 0 || len(res) == 0 {
				fmt.Fprintf(out, "freed %s, %s; they stay on the hub (bdrive open brings one back)\n", plural(n, "file"), humanBytes(bytes))
			}
			if refused > 0 {
				return fmt.Errorf("%s not freed", plural(refused, "file"))
			}
			return nil
		},
	}
}

func catCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "cat <file>...",
		Short: "Print a synced file, fetching it from the hub if it is not on disk",
		Long: `Print files of a synced project. A file on disk is read from disk; a file
lazy mode keeps on the hub is read from the local cache, or fetched from the
hub and cached.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cwd, err := os.Getwd()
			if err != nil {
				return err
			}
			v, err := openView(cmd.Context(), cwd, true)
			if err != nil {
				return err
			}
			defer v.close()
			for _, a := range args {
				rel, err := v.rel(a)
				if err != nil {
					return err
				}
				rc, _, err := v.open(cmd.Context(), rel)
				if err != nil {
					return largeHint(err, v.sess.AllowLarge)
				}
				_, err = io.Copy(cmd.OutOrStdout(), rc)
				rc.Close()
				if err != nil {
					return err
				}
			}
			return nil
		},
	}
}

func lsCmd() *cobra.Command {
	var recursive bool
	c := &cobra.Command{
		Use:   "ls [folder]",
		Short: "List a synced folder, including files kept on the hub",
		Long: `List a folder of a synced project as the project holds it. Files lazy mode
keeps on the hub are listed too, marked "on hub" — read them with bdrive cat.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir, err := absFolder(args)
			if err != nil {
				return err
			}
			v, err := openView(cmd.Context(), dir, false)
			if err != nil {
				return err
			}
			defer v.close()
			rel, err := v.rel(dir)
			if err != nil {
				return err
			}
			rows := listDir(v.files(), rel, recursive)
			if len(rows) == 0 {
				return fmt.Errorf("%s: no synced files here", dir)
			}
			out := cmd.OutOrStdout()
			for _, r := range rows {
				fmt.Fprintln(out, safeField(r, 400))
			}
			return nil
		},
	}
	c.Flags().BoolVarP(&recursive, "recursive", "R", false, "list every file below the folder")
	return c
}

// listDir renders the entries under dir: one level (folders end in /) or,
// recursive, every file. Sizes are human; files not on disk say "on hub".
func listDir(files map[string]entry, dir string, recursive bool) []string {
	prefix := ""
	if dir != "" {
		prefix = dir + "/"
	}
	dirs := map[string]bool{}
	var rows []string
	for rel, e := range files {
		if !strings.HasPrefix(rel, prefix) {
			continue
		}
		name := rel[len(prefix):]
		if i := strings.IndexByte(name, '/'); i >= 0 && !recursive {
			dirs[name[:i+1]] = true
			continue
		}
		where := ""
		if !e.onDisk {
			where = "  (on hub)"
			if e.tooLarge {
				where = "  (on hub, >100 MiB)"
			}
		}
		rows = append(rows, fmt.Sprintf("%-40s %10s%s", name, humanBytes(e.size), where))
	}
	for d := range dirs {
		rows = append(rows, d)
	}
	sort.Strings(rows)
	return rows
}

// parseSize reads "65536", "64KiB", "64K", "2GiB", "1.5MB" (binary units).
func parseSize(s string) (int64, error) {
	t := strings.ToUpper(strings.TrimSpace(s))
	mult := int64(1)
	for _, u := range []struct {
		suf string
		m   int64
	}{{"KIB", 1 << 10}, {"MIB", 1 << 20}, {"GIB", 1 << 30}, {"KB", 1 << 10}, {"MB", 1 << 20}, {"GB", 1 << 30}, {"K", 1 << 10}, {"M", 1 << 20}, {"G", 1 << 30}, {"B", 1}} {
		if strings.HasSuffix(t, u.suf) {
			t, mult = strings.TrimSpace(strings.TrimSuffix(t, u.suf)), u.m
			break
		}
	}
	f, err := strconv.ParseFloat(t, 64)
	if err != nil || f <= 0 {
		return 0, fmt.Errorf("%q is not a size (try 64KiB or 2GiB)", s)
	}
	return int64(f * float64(mult)), nil
}
