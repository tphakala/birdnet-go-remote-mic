//go:build linux

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"github.com/tphakala/birdnet-go-remote-mic/internal/config"
	"github.com/tphakala/birdnet-go-remote-mic/internal/notify"
	"github.com/tphakala/birdnet-go-remote-mic/internal/releasemanifest"
	"github.com/tphakala/birdnet-go-remote-mic/internal/service"
	"github.com/tphakala/birdnet-go-remote-mic/internal/update"
)

// stateDirFor is where the appliance keeps its own files: the directory holding
// the management certificate, which a service install points at its state
// directory (--cert-dir).
func stateDirFor(cfg *config.Config, cfgPath string) string {
	if dir := cfg.Management.CertDir; dir != "" {
		return dir
	}
	return filepath.Dir(cfgPath)
}

// updateDirFor is the update staging directory: DirName inside the state
// directory, the directory the root updater watches.
func updateDirFor(cfg *config.Config, cfgPath string) string {
	return filepath.Join(stateDirFor(cfg, cfgPath), update.DirName)
}

// newUpdateManager wires the release update subsystem: the verifying fetcher,
// the stager, and the install detection that decides whether the one-button
// update is offered. It returns nil, with the reason logged, only when the
// compiled-in release keys do not parse, which a release build's CI prevents.
func newUpdateManager(ctx context.Context, dir string, center notify.Publisher) *update.Manager {
	trusted, err := releasemanifest.TrustedKeys()
	if err != nil {
		log.Printf("update: release keys: %v; update checks are off", err)
		return nil
	}
	ua := "remote-mic/" + version
	fetcher := &update.Fetcher{Client: http.DefaultClient, Base: update.DefaultBase, Trusted: trusted, UserAgent: ua}
	stager := &update.Stager{Dir: dir, Client: http.DefaultClient, UserAgent: ua, Target: update.RunningTarget()}
	d := &installDetector{dir: dir}
	return update.NewManager(ctx, &update.Config{
		Running:   version,
		Fetch:     fetcher.Latest,
		Stage:     stager.Stage,
		Dir:       dir,
		Install:   d.detect(),
		Detect:    d.detect,
		Publisher: center,
	})
}

// Seams for the running binary, the installed units and the root-only check
// of the service binary, so a test can stand in for a service install without
// one on the host.
var (
	runningExe           = os.Executable
	installedBinPaths    = service.InstalledBinPaths
	installedStateDir    = service.InstalledUpdaterStateDir
	rootOnlyFile         = update.CheckRootOnlyFile
	outdatedUnitSettings = service.OutdatedUnitSettings
)

// applianceSource is the Source of a notification about the appliance itself
// rather than one of its devices.
const applianceSource = "appliance"

// outdatedUnitKey is the notification condition for an outdated service unit.
const outdatedUnitKey = "system:unit"

// noteOutdatedUnit logs and raises a notice when the installed unit this run
// started from lacks a setting the current one has, since no update rewrites
// it. It is called once per start and nothing clears it: this run keeps the
// old unit's settings until the restart the notice asks for.
func noteOutdatedUnit(pub notify.Publisher, updateDir string) {
	missing := outdatedUnitSettings()
	if len(missing) == 0 {
		return
	}
	inst := detectInstall(updateDir, func(string, ...any) {}) // only its advice is wanted here
	msg := fmt.Sprintf("run started from a %s that an earlier release wrote and that lacks %s; an update does not change the installed unit. To write the current one, %s, and %s.",
		service.DefaultUnitName, strings.Join(missing, ", "), inst.RerunInstall(), update.RestartService)
	log.Printf("service: this %s", msg)
	pub.Onset(notify.Notification{
		Severity: notify.SeverityInfo,
		Category: notify.CategorySystem,
		Key:      outdatedUnitKey,
		Source:   applianceSource,
		Title:    "The service unit is from an older release",
		Message:  "This " + msg,
	})
}

// installDetector reads the installation for the update manager, which asks
// again on a status read and on every press of Update (update.Config.Detect),
// so a service install run while the appliance is up is noticed without a
// restart. A service install that moved the state directory is the exception
// to what that wins: this process keeps staging into the state directory it
// started with, so the button stays off until it restarts (see detectInstall).
// It logs a problem once rather than on every read, and again after
// the problem cleared and returned.
type installDetector struct {
	dir string

	mu   sync.Mutex
	last string // the problem logged by the last read, "" when it found none
}

// detect is update.Config.Detect.
func (d *installDetector) detect() update.Install {
	var msg string
	inst := detectInstall(d.dir, func(format string, args ...any) { msg = fmt.Sprintf(format, args...) })
	d.mu.Lock()
	defer d.mu.Unlock()
	if msg != d.last {
		if msg != "" {
			log.Print(msg)
		}
		d.last = msg
	}
	return inst
}

// detectInstall classifies this installation from the running binary's path,
// the installed systemd units, and dpkg's file lists. The one-button update
// also needs the staging directory the installer creates; without it the
// root updater has nothing to watch, and it must be the one the installed
// updater unit watches: a service install run with another --state-dir leaves
// this process staging into the old one until it restarts, so the button goes
// off with the restart advice. An updater unit whose state directory cannot be
// read keeps the button, so an unusual but working install is not locked out.
// An installed unit that cannot be read
// means this install cannot update itself; the reason goes to logf, and the hints
// that send the operator to `service install` name this binary's path when
// only root can change it (update.CheckRootOnlyFile). A binary
// that would otherwise be called run by hand gets the neutral by-hand hint
// (see unreadableUnitHint).
func detectInstall(dir string, logf func(format string, args ...any)) update.Install {
	exe, err := runningExe()
	if err == nil {
		exe, err = filepath.EvalSymlinks(exe)
	}
	if err != nil {
		logf("update: locate the running binary: %v", err)
		return update.Install{Method: update.MethodManual, Hint: "Download the release for this system from the release page and replace this binary"}
	}
	app, upd, err := installedBinPaths()
	if err != nil {
		logf("update: cannot read the installed units, so this install cannot update itself: %v", err)
	}
	inst := update.DetectInstall(update.InstallEnv{Exe: exe, ServiceBinPath: app, UpdaterBinPath: upd, DpkgOwns: service.PackageOwns, RootOnly: rootOnlyFile})
	inst = unreadableUnitHint(inst, exe, app, err)
	if inst.CanApply {
		// The restart advice comes before the missing-directory one: with the
		// state directory moved, re-running install does not help. It is
		// advised, never done, because a restart drops every stream.
		updaterDir := ""
		if s := installedStateDir(); s != "" {
			updaterDir = filepath.Join(s, update.DirName)
		}
		if updaterDir != "" && !sameDir(updaterDir, dir) {
			inst.CanApply = false
			inst.Hint = stateDirMovedHint(dir, updaterDir)
			logf("update: the root updater watches %s, not %s where this process stages; restart the service to use it", updaterDir, dir)
		} else if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
			inst.CanApply = false
			inst.Hint = stagingDirHint(inst, dir)
		}
	}
	return inst
}

// sameDir reports whether a and b name the same directory: equal after
// making them absolute and, where they resolve, following symlinks.
func sameDir(a, b string) bool {
	return canonDir(a) == canonDir(b)
}

func canonDir(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		abs = filepath.Clean(p)
	}
	return resolveExisting(abs)
}

// resolveExisting follows the symlinks of the deepest part of the absolute
// path abs that exists, so a staging directory not created yet still compares
// equal through a symlinked state directory.
func resolveExisting(abs string) string {
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved
	}
	parent := filepath.Dir(abs)
	if parent == abs {
		return abs
	}
	return filepath.Join(resolveExisting(parent), filepath.Base(abs))
}

// stateDirMovedHint tells the operator that a service install moved the
// state directory, so the staging directory the installed root updater
// watches (updaterDir) is not the one this process stages into (dir) until
// the service restarts.
func stateDirMovedHint(dir, updaterDir string) string {
	return "The installed root updater watches " + updaterDir + ", but this process still stages into " + dir + ", the state directory it started with. To use the installed one, " + update.RestartService
}

// stagingDirHint tells the operator to re-run install (see
// update.Install.RerunInstall) to create the staging directory dir.
func stagingDirHint(inst update.Install, dir string) string {
	return "To create the update staging directory " + dir + ", " + inst.RerunInstall() + ", and " + update.RestartService
}

// unreadableUnitHint keeps a manual install from being told it is run by hand,
// or to install a service, when the reason it has no service path is that the
// installed unit could not be read: the service may well be there. An error
// from the updater unit alone leaves the service path known (serviceBin), and
// the hint that names it stays.
func unreadableUnitHint(inst update.Install, exe, serviceBin string, unitErr error) update.Install {
	if unitErr != nil && serviceBin == "" && inst.Method == update.MethodManual {
		inst.Hint = "Download the release for this system from the release page and replace " + exe
	}
	return inst
}

// runServiceApplyUpdate is `remote-mic service apply-update`, the root
// updater the remote-mic-update.service unit runs when the appliance stages
// a release. It is not meant to be run by hand, so it never escalates.
func runServiceApplyUpdate(args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("service apply-update", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		out(stderr, "Usage: remote-mic service apply-update [flags]\n\n"+
			"Install an update the appliance staged. Run by the remote-mic-update\n"+
			"systemd unit as root; not meant to be run by hand.\n\nFlags:\n")
		fs.PrintDefaults()
	}
	binPath := fs.String("bin-path", service.DefaultBinPath, "installed binary to replace")
	stateDir := fs.String("state-dir", service.DefaultStateDir, "state directory holding the update staging directory")
	if err := parseNoArgs(fs, args); err != nil {
		return err
	}
	if geteuid() != 0 {
		return fmt.Errorf("apply-update must run as root (it is started by %s)", service.UpdateServiceUnit)
	}
	// systemd stops the updater with SIGTERM (a shutdown, service uninstall,
	// or the unit's start timeout). Cancelling ctx then makes a pending health
	// wait roll back rather than leave an unverified binary installed.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	return applyUpdate(ctx, *binPath, *stateDir)
}

// applyUpdate is a seam so the command's flag handling is testable without
// installing anything.
var applyUpdate = func(ctx context.Context, binPath, stateDir string) error {
	trusted, err := releasemanifest.TrustedKeys()
	if err != nil {
		return err
	}
	sd := service.NewSystemd()
	a := &update.Applier{
		StateDir: stateDir,
		BinPath:  binPath,
		Unit:     service.DefaultUnitName,
		Running:  version,
		Target:   update.RunningTarget(),
		Trusted:  trusted,
		Restart:  sd.Restart,
		MainPID:  sd.MainPID,
		Version: func(ctx context.Context, bin string) (string, error) {
			b, err := exec.CommandContext(ctx, bin, "version").Output() //nolint:gosec // bin is the staged binary, verified against the signed manifest
			if ee, ok := errors.AsType[*exec.ExitError](err); ok && len(ee.Stderr) > 0 {
				err = fmt.Errorf("%w: %q", err, truncate(strings.TrimSpace(string(ee.Stderr)), 200))
			}
			return string(b), err
		},
	}
	return a.Apply(ctx)
}

// truncate shortens s to at most n bytes for a log or status message.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
