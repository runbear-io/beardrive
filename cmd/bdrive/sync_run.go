package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/spf13/cobra"

	"github.com/runbear-io/beardrive/internal/config"
	"github.com/runbear-io/beardrive/internal/daemon"
	"github.com/runbear-io/beardrive/internal/store"
)

// startSync brings a project folder live: register the mount, open the
// volume store, run the initial cycle, start the background daemon. Called
// by `bdrive init` (and by anything that needs to resume a stopped project).
// errDaemonStart marks the ONE startSync failure that leaves a working mount
// behind: the folder is enrolled, the project exists and the first cycle ran
// — only the background daemon did not come up, which the next bdrive command
// in the folder heals. A caller that already created files (the desktop
// connect step) must report it, never unwind over it.
var errDaemonStart = errors.New("start sync daemon")

func startSync(ctx context.Context, folder string, proj config.Project, foreground bool, scanInterval, remoteInterval time.Duration) error {
	// EnrollMount, not ResolveMount: creating the registry row is the
	// enrollment gesture and startSync is `bdrive init`'s path, the one place
	// that may do it. Every other command resolves without enrolling.
	if _, _, err := config.EnrollMount(folder); err != nil {
		return err
	}
	// No workspace-manifest refresh here on purpose. `daemon.Run` does it, off
	// the startup path, and covers every gesture that reaches a daemon;
	// repeating it inline here put an unbounded directory scan in front of
	// `bdrive init` and of the desktop connect's sync step, either of which a
	// single wedged sibling folder could hang forever. The narrow case it
	// covered — a daemon that never spawns — leaves the index stale until the
	// next start, which is exactly what an index is allowed to do.
	vdir, err := config.VolumeDir(proj.ID)
	if err != nil {
		return err
	}
	if st, err := store.Open(vdir); err != nil {
		return err
	} else {
		_ = st.Close()
	}
	// init is the one gesture that (re)consents to syncing: clear any pause
	// left by `bdrive stop` so the daemon and the agent hooks run again.
	if err := store.SetPausedMount(vdir, proj.ID, false); err != nil {
		return err
	}

	// Initial cycle: import existing files, pull remote state.
	sess, _, err := openSession(ctx, folder, true)
	if err != nil {
		return err
	}
	sess.OnProgress = progressReporter() // the initial import is the slow one
	res, err := sess.Cycle(ctx)
	closeSession(sess)
	if err != nil {
		return err
	}
	printCycle(res)

	if foreground {
		return daemon.Run(folder, scanInterval, remoteInterval)
	}
	pid, err := daemon.Start(folder, vdir, scanInterval, remoteInterval)
	if err != nil {
		return fmt.Errorf("%w: %w", errDaemonStart, err)
	}
	fmt.Printf("  daemon:  running (pid %d, scan %s, remote sync %s)\n", pid, scanInterval, remoteInterval)
	return nil
}

// stopCmd pauses syncing for a project folder (files stay on disk; run
// `bdrive init` again to resume).
func stopCmd() *cobra.Command {
	var forget bool
	var all bool
	c := &cobra.Command{
		Use:     "stop [folder]",
		Aliases: []string{"pause"},
		Short:   "Stop syncing a project folder",
		Long: `Stop the sync daemon for a project folder. Files stay on disk and the
project's local history is kept; run "bdrive init" in the folder to resume.

With --forget the mount is also removed from this device's registry (the
folder's .bdrive settings and the local volume data are kept).`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if all {
				if len(args) != 0 {
					return fmt.Errorf("--all cannot be combined with a folder")
				}
				mounts, err := config.LoadMounts()
				if err != nil {
					return err
				}
				volumes := make(map[string]bool)
				// Publish every pause before waking the supervisor, including
				// every mount sharing a volume that is about to be stopped.
				for id := range mounts {
					vdir, err := config.VolumeDir(id)
					if err != nil {
						return err
					}
					if err := store.SetPausedMount(vdir, id, true); err != nil {
						return err
					}
					if err := store.SetPaused(vdir, true); err != nil {
						return err
					}
					volumes[vdir] = true
				}
				for vdir := range volumes {
					if _, err := daemon.Stop(vdir); err != nil {
						return err
					}
				}
				for id, mi := range mounts {
					if err := config.RememberVolumeRemote(id, mi.Remote); err != nil {
						return err
					}
					if forget {
						if err := config.ForgetMount(id); err != nil {
							return err
						}
						fmt.Printf("forgot mount %s (local volume data kept under ~/.bdrive/volumes/%s)\n", id, id)
					}
				}
				fmt.Printf("stopped syncing %d enrolled project(s) on this device (run `bdrive init` to resume)\n", len(mounts))
				return nil
			}
			folder, err := absFolder(args)
			if err != nil {
				return err
			}
			proj, err := mustProject(folder)
			if err != nil {
				return err
			}
			vdir, err := config.VolumeDir(proj.ID)
			if err != nil {
				return err
			}
			mounts, err := config.LoadMounts()
			if err != nil {
				return err
			}
			sibling := false
			for otherID, otherMI := range mounts {
				if otherID == proj.ID || otherMI.Path == "" || !config.IsMount(otherMI.Path) {
					continue
				}
				ov, err := config.VolumeDir(otherID)
				if err != nil || ov != vdir || store.PausedMount(vdir, otherID) {
					continue
				}
				sibling = true
				break
			}
			// Pause only this mount. A shared sibling keeps the volume daemon
			// alive and continues syncing through the shared store.
			if err := store.SetPausedMount(vdir, proj.ID, true); err != nil {
				return err
			}
			if !sibling {
				if err := store.SetPaused(vdir, true); err != nil {
					return err
				}
			}
			var stopped bool
			if sibling {
				_, stopped = daemon.Running(vdir)
				daemon.WakeSupervisor()
			} else {
				stopped, err = daemon.Stop(vdir)
				if err != nil {
					return err
				}
			}
			if stopped {
				fmt.Printf("stopped syncing %s (run `bdrive init` to resume)\n", folder)
			} else {
				fmt.Printf("no sync daemon running for %s; syncing paused (run `bdrive init` to resume)\n", folder)
			}
			if err := config.RememberVolumeRemote(proj.ID, proj.Remote); err != nil {
				return err
			}
			if forget {
				if err := config.ForgetMount(proj.ID); err != nil {
					return err
				}
				fmt.Printf("forgot mount %s (local volume data kept under ~/.bdrive/volumes/%s)\n", proj.ID, proj.ID)
			}
			return nil
		},
	}
	c.Flags().BoolVar(&forget, "forget", false, "also remove the mount from this device's registry")
	c.Flags().BoolVar(&all, "all", false, "stop syncing all enrolled projects on this device")
	return c
}
