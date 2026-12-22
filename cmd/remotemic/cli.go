//go:build linux

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/tphakala/birdnet-go-remote-mic/internal/audio"
	"github.com/tphakala/birdnet-go-remote-mic/internal/config"
	"github.com/tphakala/birdnet-go-remote-mic/internal/filesource"
	"github.com/tphakala/birdnet-go-remote-mic/internal/schedbatch"
	"github.com/tphakala/birdnet-go-remote-mic/internal/service"
)

// serveFn and listDevicesFn are the serve and devices list entry points behind a
// seam so dispatch routing is testable without starting the appliance or
// touching audio hardware.
var (
	serveFn       = runServe
	listDevicesFn = runListDevices
)

// captureDevices enumerates the host's capture devices and resolveDevice maps
// one configured id to the device it names right now. They are package vars so
// reportCheck (serve --check) and devices list are testable without ALSA
// hardware: a test can inject a known device list or a probe failure.
var (
	captureDevices = audio.Enumerate
	resolveDevice  = audio.Resolve
)

// configEnv names the environment variable that supplies the config path when
// --config is not given. The installed unit sets it for the appliance; a
// command run by hand finds the same file through the unit (see resolveConfig).
const configEnv = service.ConfigEnv

// configDefault is the config file a command uses when no flag, environment
// variable, or installed unit names one: config.yaml in the working directory.
const configDefault = "config.yaml"

// installedConfig reports the installed appliance unit's config path and
// account, or why they cannot be known. A variable so tests never read the
// host's real units.
var installedConfig = service.InstalledConfig

// configSource says where a command's config path came from.
type configSource int

const (
	fromFlag    configSource = iota // --config
	fromEnv                         // $REMOTEMIC_CONFIG
	fromUnit                        // the installed remote-mic.service
	fromCwd                         // config.yaml in the working directory
	fromService                     // config.yaml in the working directory of a serve systemd started
)

// configRef is the config file a command acts on, where that choice came from,
// and the installed unit's config path and account ("" when there is no
// installed unit or it names none), which permission hints use.
type configRef struct {
	path     string
	source   configSource
	unitPath string
	unitUser string
}

// configFlag registers the shared --config flag on fs. It has no default of its
// own: resolveConfig picks one after parsing, so the help text does not
// print a path that depends on the environment.
func configFlag(fs *flag.FlagSet) *string {
	return fs.String("config", "", "path to the YAML config file (default: $"+configEnv+
		", else the installed service's config, else ./"+configDefault+")")
}

// resolveConfig picks the config a command acts on: --config (flagVal), then
// $REMOTEMIC_CONFIG when non-empty, then the config the installed unit names,
// then config.yaml in the working directory. The unit comes before the working
// directory so a command run by hand on an installed appliance acts on the
// file the appliance uses, from any directory and as any account, rather than
// on a stray config.yaml. When the unit is installed but its config cannot be
// known from its files, resolution fails rather than guessing, unless --config
// or $REMOTEMIC_CONFIG names the file. When the unit wins over a config.yaml
// that exists here, a line written to note says which file is used; a
// --quiet command passes io.Discard. fs is the command's parsed flag set: a --config
// given but empty is a usage error rather than a fall through to the
// appliance's own config (an unset shell variable in a script).
//
// The unit is read even when --config or $REMOTEMIC_CONFIG decides the path,
// because the permission hint compares the chosen path with the unit's.
func resolveConfig(fs *flag.FlagSet, flagVal string, note io.Writer) (configRef, error) {
	var ref configRef
	given := false
	fs.Visit(func(f *flag.Flag) { given = given || f.Name == "config" })
	if given && flagVal == "" {
		return ref, badUsage(errors.New("--config is empty"))
	}
	var unitErr error
	ref.unitPath, ref.unitUser, unitErr = installedConfig()
	switch env := os.Getenv(configEnv); {
	case flagVal != "":
		ref.path, ref.source = flagVal, fromFlag
	case env != "":
		ref.path, ref.source = env, fromEnv
	case unitErr != nil:
		return ref, fmt.Errorf("cannot tell which config %s uses (%w); pass --config", service.DefaultUnitName, unitErr)
	case ref.unitPath != "":
		ref.path, ref.source = ref.unitPath, fromUnit
		if _, err := os.Stat(configDefault); err == nil {
			out(note, "remote-mic: using %s (from %s); ./%s is ignored, pass --config to use it\n",
				ref.path, service.DefaultUnitName, configDefault)
		}
	default:
		ref.path, ref.source = configDefault, fromCwd
	}
	return ref, nil
}

// out writes formatted CLI text to w, discarding the write error: output to
// stdout or stderr is best-effort, and a failed write there is unrecoverable and
// not worth surfacing.
func out(w io.Writer, format string, a ...any) {
	_, _ = fmt.Fprintf(w, format, a...)
}

// dispatch routes CLI arguments (os.Args[1:]) to a command and returns the
// process exit code. Commands are noun-verb groups (token get, devices list),
// plus the top-level serve and version. serve is the implicit default: a bare
// invocation, or one whose first argument is a flag, runs the appliance.
func dispatch(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return toExit(serveFn(nil, stderr), stderr)
	}
	switch args[0] {
	case "version":
		out(stdout, "remote-mic %s\n", version)
		return 0
	case "devices":
		return runDevices(args[1:], stdout, stderr)
	case "token":
		return runToken(args[1:], stdout, stderr)
	case "service":
		return runService(args[1:], stdout, stderr)
	case "serve":
		return toExit(serveFn(args[1:], stderr), stderr)
	}
	if isHelp(args[0]) {
		usage(stdout)
		return 0
	}
	if strings.HasPrefix(args[0], "-") {
		// The version flag works in any position, so `--config x.yaml -v` prints
		// the version instead of starting the appliance.
		for _, a := range args {
			switch a {
			case "-v", "--version", "-version":
				out(stdout, "remote-mic %s\n", version)
				return 0
			}
		}
		// Bare flags with no subcommand: run the appliance (implicit serve).
		return toExit(serveFn(args, stderr), stderr)
	}
	out(stderr, "unknown command %q\n\n", args[0])
	usage(stderr)
	return 2
}

// isHelp reports whether arg asks a command group for its usage.
func isHelp(arg string) bool {
	return arg == "help" || arg == "-h" || arg == "--help"
}

// usageError marks a command-line usage problem (a bad flag or a stray
// argument) so toExit maps it to exit code 2, matching an unknown command,
// rather than the generic 1. printed is true when the flag package has already
// written the message and usage to stderr (a Parse failure), so toExit does not
// print it a second time; a usage error raised after a successful parse
// (printed false) is printed by toExit like any other error.
type usageError struct {
	err     error
	printed bool
}

func (e *usageError) Error() string { return e.err.Error() }
func (e *usageError) Unwrap() error { return e.err }

// parseFailed wraps an error from flag.FlagSet.Parse, which has already reported
// it to the command's stderr with usage, so toExit exits 2 without repeating it.
func parseFailed(err error) error { return &usageError{err: err, printed: true} }

// badUsage wraps an argument-validation error raised after a successful parse
// (the flag package has printed nothing), so toExit prints it and exits 2.
func badUsage(err error) error { return &usageError{err: err, printed: false} }

// toExit maps a subcommand's error to an exit code, printing it to stderr. A
// flag.ErrHelp (a -h request) is not an error: the FlagSet already printed its
// usage, so exit 0. A usageError is command-line misuse and exits 2, matching an
// unknown command; the flag package's own message is not repeated.
func toExit(err error, stderr io.Writer) int {
	switch {
	case err == nil:
		return 0
	case errors.Is(err, flag.ErrHelp):
		return 0
	}
	if ue, ok := errors.AsType[*usageError](err); ok {
		if !ue.printed {
			out(stderr, "remote-mic: %v\n", err)
		}
		return 2
	}
	out(stderr, "remote-mic: %v\n", err)
	return 1
}

// usage prints the top-level command summary.
func usage(w io.Writer) {
	out(w, `remote-mic - remote microphone appliance for BirdNET-Go

Usage:
  remote-mic [serve] [flags]     capture and serve (the default)
  remote-mic token <command>     manage the shared access token (get, generate, set, clear)
  remote-mic devices <command>   inspect capture devices (list)
  remote-mic service <command>   install and manage the systemd service (install, uninstall, status)
  remote-mic version             print version and exit

Commands that read the config take --config, which defaults to $`+configEnv+`,
then the installed service's config, then config.yaml in the working directory.
Run a command with -h to see its flags.
`)
}

// startedBySystemd reports whether systemd started this process: it sets
// INVOCATION_ID for every unit it starts (systemd.exec(5)), while an ssh
// login shell and sudo without -E do not carry it (checked on the test
// appliance). A shell that itself runs under systemd, or sudo -E, does.
func startedBySystemd() bool { return os.Getenv("INVOCATION_ID") != "" }

// runAsUnitCommand reports whether systemd runs this process as a unit's own
// command (an Exec line such as the installed unit's ExecStartPre), rather
// than a shell or script the unit started: it names the PID it started in
// SYSTEMD_EXEC_PID (systemd.exec(5), since version 248), which a child
// inherits but does not match.
func runAsUnitCommand() bool { return os.Getenv("SYSTEMD_EXEC_PID") == strconv.Itoa(os.Getpid()) }

// startedByInstalledUnit reports whether the installer's unit started this
// process, as far as the process can tell: systemd started it with
// $REMOTEMIC_CONFIG set, which that unit does. A unit written by hand, or a
// shell systemd started (see startedBySystemd), with the variable set passes
// for it too.
func startedByInstalledUnit() bool { return startedBySystemd() && os.Getenv(configEnv) != "" }

// runAppliance starts the appliance. A variable so tests of runServe's
// checks do not start it.
var runAppliance = run

// applySchedBatch switches the process threads to SCHED_BATCH. A variable so
// tests of runServe leave the test binary's scheduling alone.
var applySchedBatch = schedbatch.Apply

// runServe parses the serve flags and starts the appliance. Run by hand,
// serve refuses an account other than the config's owner, as the token
// commands do: it would create a lock, a first config or a certificate the
// appliance's own account cannot open. A start by systemd is exempt, however
// the config was named, so a User= in a unit or drop-in never turns a start
// into a restart loop, and --check only reads. A serve that goes ahead
// without --check first switches its threads to SCHED_BATCH.
func runServe(args []string, stderr io.Writer) error {
	ref, ov, check, pprofAddr, err := parseServeFlags(args, stderr)
	if err != nil {
		return err
	}
	if !check && !startedBySystemd() {
		if err := checkOwner(ref.path, "serve", args); err != nil {
			return err
		}
	}
	if !check {
		switchToBatch()
	}
	return runAppliance(ref.path, ov, check, pprofAddr)
}

// switchToBatch moves the process threads to SCHED_BATCH before the
// appliance starts any goroutine, so fewer threads exist to switch and the
// ones the runtime starts later inherit the policy. It is never fatal: the
// default policy serves too, only with more wakeup preemptions.
func switchToBatch() {
	res, err := applySchedBatch()
	if err != nil {
		log.Printf("scheduling: SCHED_BATCH not fully applied: %v", err)
		return
	}
	log.Printf("scheduling: switched %d threads to SCHED_BATCH (%d already on it, %d left on another policy)",
		res.Switched, res.AlreadyBatch, res.OtherPolicy)
}

// parseServeFlags parses the serve flags into the config (resolved by
// resolveConfig), the set of config overrides (only the flags actually passed,
// so precedence is flag > config > default via applyServeOverrides), the
// --check switch, and the optional pprof listen address. It is separated from
// runServe so the flag-name-to-override-key mapping is unit-testable without
// starting the appliance. Stray positional arguments are rejected rather than
// silently ignored, and a config that cannot be resolved is an error.
func parseServeFlags(args []string, stderr io.Writer) (cfg configRef, ov serveOverrides, check bool, pprofAddr string, err error) {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		out(stderr, "Usage: remote-mic [serve] [flags]\n\n"+
			"Capture local audio and serve it over RTSP. Flags override the config\n"+
			"file for this run only and are never written back to it; use\n"+
			"--flag=false for the boolean toggles.\n\nFlags:\n")
		fs.PrintDefaults()
	}
	path := configFlag(fs)
	listen := fs.String("listen", "", "RTSP listen address host:port (overrides config)")
	mgmtListen := fs.String("mgmt-listen", "", "HTTPS management listen address host:port (overrides config)")
	certDir := fs.String("cert-dir", "", "directory for the self-signed management certificate (overrides config)")
	management := fs.Bool("management", true, "serve the management API and web UI (use --management=false to disable)")
	discovery := fs.Bool("discovery", true, "advertise devices over mDNS (use --discovery=false to disable)")
	checkFlag := fs.Bool("check", false, "validate the config and configured devices, then exit without serving")
	pprof := fs.String("pprof", "", "serve net/http/pprof diagnostics on host:port with no authentication (off by default; bind to loopback such as 127.0.0.1:6060, it exposes profiles and stack dumps)")
	if err := parseNoArgs(fs, args); err != nil {
		return configRef{}, serveOverrides{}, false, "", err
	}
	ov = serveOverrides{
		listen:     *listen,
		mgmtListen: *mgmtListen,
		certDir:    *certDir,
		management: *management,
		discovery:  *discovery,
		set:        make(map[string]bool),
	}
	fs.Visit(func(f *flag.Flag) { ov.set[f.Name] = true })
	// A serve that systemd started (it sets INVOCATION_ID) with neither
	// --config nor $REMOTEMIC_CONFIG runs from a unit someone wrote
	// themselves (the installer's unit sets the variable), so it keeps the
	// working directory's config.yaml, as before the installed unit was
	// consulted: following the installed unit there would stop that unit.
	if !ov.set["config"] && startedBySystemd() && !startedByInstalledUnit() {
		return configRef{path: configDefault, source: fromService}, ov, *checkFlag, *pprof, nil
	}
	ref, err := resolveConfig(fs, *path, stderr)
	if err != nil {
		return configRef{}, serveOverrides{}, false, "", err
	}
	return ref, ov, *checkFlag, *pprof, nil
}

// runDevices routes the devices command group and returns the exit code.
func runDevices(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		devicesUsage(stderr)
		return 2
	}
	if args[0] == "list" {
		fs := flag.NewFlagSet("devices list", flag.ContinueOnError)
		fs.SetOutput(stderr)
		fs.Usage = func() {
			out(stderr, "Usage: remote-mic devices list\n\n"+
				"List the host's capture devices: the id to put in a device's config\n"+
				"entry, its current ALSA address, and its label. The id names the\n"+
				"physical device and survives reboots; the address does not.\n")
		}
		if err := parseNoArgs(fs, args[1:]); err != nil {
			return toExit(err, stderr)
		}
		return toExit(listDevicesFn(stdout), stderr)
	}
	if isHelp(args[0]) {
		devicesUsage(stdout)
		return 0
	}
	out(stderr, "unknown devices command %q\n\n", args[0])
	devicesUsage(stderr)
	return 2
}

// devicesUsage prints the devices command summary.
func devicesUsage(w io.Writer) {
	out(w, `Inspect the host's capture devices.

Usage:
  remote-mic devices list   list capture devices (id, address and label)
`)
}

// runListDevices prints the id, current address and label of every capture
// device on the host.
func runListDevices(w io.Writer) error {
	devs, err := captureDevices()
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	out(tw, "ID\tALSA\tLABEL\n")
	for _, d := range devs {
		label := d.Label
		if !d.IDStable {
			label += " (no stable id; card index (can change after a reboot))"
		}
		out(tw, "%s\t%s\t%s\n", d.ID, d.HWAddr, label)
	}
	return tw.Flush()
}

// reportCheck validates cfg and reports which hardware each configured device
// id resolves to on the host, writing a summary to w. It returns the validation
// error for an invalid config (so `serve --check` exits nonzero, like
// `nginx -t`), but a device that is not currently present is only noted, not
// fatal, because the appliance tolerates a missing device by skipping it. A
// file device is checked by opening its source (unless systemd runs the check,
// see fileCheckStatus), not by resolving hardware, and host enumeration runs
// only when some device is not a file device.
func reportCheck(cfg *config.Config, w io.Writer) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	out(w, "config OK: %d device(s), RTSP %s\n", len(cfg.Devices), cfg.Listen)
	// A file device needs no host enumeration, so a config of file devices alone
	// never probes ALSA (and prints no probe failure in a container without it).
	var derr error
	if slices.ContainsFunc(cfg.Devices, func(d config.Device) bool { return !config.IsVirtualID(d.Device) }) {
		_, derr = captureDevices()
	}
	if derr != nil {
		// The host enumeration failed wholesale (no readable device listing), so
		// per-device resolution would fail too and print "Cannot resolve" for
		// every entry, which tells the operator nothing about the hardware. Report
		// the probe failure once and mark every device unknown instead.
		out(w, "  (device probe unavailable: %v)\n", derr)
		for i := range cfg.Devices {
			d := &cfg.Devices[i]
			if config.IsVirtualID(d.Device) {
				out(w, "  %-20s %s  %s\n", d.Name, d.Device, checkStatus(d, nil))
				continue
			}
			out(w, "  %-20s %s  unknown\n", d.Name, d.Device)
		}
		return nil
	}
	// owner maps a resolved hardware address to the first ENABLED entry that
	// claims it, matching how the appliance opens enabled entries in config order
	// and refuses a later enabled entry naming the same device through another id.
	// A disabled entry is never opened, so it does not claim hardware and is not
	// reported as a duplicate (see checkStatus).
	owner := make(map[string]string, len(cfg.Devices))
	for i := range cfg.Devices {
		d := &cfg.Devices[i]
		out(w, "  %-20s %s  %s\n", d.Name, d.Device, checkStatus(d, owner))
	}
	return nil
}

// checkStatus describes what one configured device id resolves to for
// reportCheck, recording a present device's address in owner. A file id
// reports what its source would play, notes a path the installed service
// cannot see, and never touches owner.
func checkStatus(d *config.Device, owner map[string]string) string {
	if path, ok := config.FileSourcePath(d.Device); ok {
		status, detail := fileCheckStatus(d, path)
		// On the device's own line, as the card-index note is. It is lexical,
		// so it holds after a timeout too. The installed service never sees
		// such a path, so no retry recovers a failed open there: the note
		// replaces the retry hint.
		if dir, hidden := service.HiddenDir(path); hidden {
			status = strings.TrimSuffix(status, fileRetryHint) + "; " + hiddenNote(dir)
		}
		return status + detail
	}
	hw, err := resolveDevice(d.Device)
	if err != nil {
		_, msg := resolveError(d, err)
		return msg
	}
	status := "present"
	if hw.HWAddr != "" {
		status += " at " + hw.HWAddr
	}
	if hw.Label != "" {
		status += " (" + hw.Label + ")"
	}
	// Only an enabled entry is opened, and the appliance refuses a later enabled
	// entry that resolves to the same hardware (see hardwareOwner). A disabled
	// entry is never opened, so it neither claims the hardware nor is reported as
	// a duplicate: print its resolution and leave ownership to the enabled entry.
	// An empty address names no card, so it cannot be compared for ownership.
	if d.IsEnabled() && hw.HWAddr != "" {
		if first, dup := owner[hw.HWAddr]; dup {
			return status + "; same hardware as " + strconv.Quote(first) + ", so it will not be opened"
		}
		owner[hw.HWAddr] = d.Name
	}
	if config.IsCardIndexID(d.Device) {
		status += "; card index (can change after a reboot)"
		// Suggest the resolved id only when it is a stable one: a host that offers
		// no stable form resolves the index back to the same card index.
		if hw.IDStable && hw.ID != d.Device {
			status += " (use id " + hw.ID + ")"
		} else if !hw.IDStable {
			status += " (this device reports no stable id)"
		}
	}
	return status
}

// fileRetryHint follows a failed open of a file source in serve --check: the
// appliance retries every failed open, a pass with no playable audio
// included, so both kinds share it.
const fileRetryHint = "; it starts automatically once it can play"

// hiddenNote names the directory the installed unit hides a file device's
// path under, in serve --check and in the appliance's open error alike.
func hiddenNote(dir string) string {
	return "under " + dir + " (hidden from the installed service)"
}

// fileCheckStatus describes what a file device would play right now, opening
// the source as the appliance does (bounded by fileOpenTimeout): a status for
// the device's line, and the indented lines that follow it (the output is
// local, so skipped files are named, one line each). Run by systemd as a
// unit's command it opens nothing: a thread stuck in a hung mount can keep the
// process from exiting, which as ExecStartPre= keeps the service from starting
// for as long as the mount hangs. serve bounds its own open of an enabled
// device, and logs a failure.
func fileCheckStatus(d *config.Device, path string) (status, detail string) {
	if runAsUnitCommand() {
		return "file source, not opened when systemd runs this check", ""
	}
	var lines []string
	cfg := fileSourceConfig(d, path)
	cfg.Logf = func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }
	var opens fileOpens
	src, err := opens.open(context.Background(), cfg)
	switch {
	case errors.Is(err, errFileOpenTimeout):
		// The abandoned open may still log into lines: leave them unread.
		return err.Error(), ""
	case err != nil:
		status = err.Error() + fileRetryHint
		if na, ok := errors.AsType[*filesource.NoAudioError](err); ok {
			for _, s := range na.Skipped {
				lines = append(lines, s.Name+": "+s.Reason)
			}
		}
	default:
		rate, channels := src.Negotiated()
		_ = src.Close()
		status = fmt.Sprintf("file source, %d Hz, %d ch", rate, channels)
	}
	for _, l := range lines {
		detail += "\n    " + l
	}
	return status, detail
}

// serveOverrides carries the serve subcommand's config-overriding flag values
// plus the set of flags the operator actually passed. Only passed flags are
// applied, so an unset flag never clobbers a config value: precedence is
// flag > config file > built-in default. Overrides are ephemeral for the run:
// they shape the running pipeline and listeners but are never written back to
// config.yaml, and the reloader re-applies them on every hot reload so a later
// PATCH /config cannot persist them (issue #29).
type serveOverrides struct {
	listen     string
	mgmtListen string
	certDir    string
	management bool
	discovery  bool
	set        map[string]bool
}

// applyServeOverrides mutates cfg in place, applying only the flags present in
// ov.set. The paired boolean toggles (--management, --discovery) write through a
// fresh *bool so the config's tri-state (nil = default-on) becomes an explicit
// value only when the flag was given.
func applyServeOverrides(cfg *config.Config, ov serveOverrides) {
	if ov.set["listen"] {
		cfg.Listen = ov.listen
	}
	if ov.set["mgmt-listen"] {
		cfg.Management.Listen = ov.mgmtListen
	}
	if ov.set["cert-dir"] {
		cfg.Management.CertDir = ov.certDir
	}
	if ov.set["management"] {
		b := ov.management
		cfg.Management.Enabled = &b
	}
	if ov.set["discovery"] {
		b := ov.discovery
		cfg.Discovery.Enabled = &b
	}
}
