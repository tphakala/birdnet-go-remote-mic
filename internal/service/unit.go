//go:build linux

package service

import (
	"bytes"
	"fmt"
	"path/filepath"
	"text/template"

	"github.com/tphakala/birdnet-go-remote-mic/internal/update"
)

// unitTemplate is the systemd unit rendered for an install. Choices worth
// noting: Restart=always (not on-failure) is required because a UI-initiated or
// self-update restart exits the process cleanly (code 0) and relies on the
// supervisor to bring it back, which on-failure would not do; ordering after
// remote-fs.target makes a certificate or config on a network mount less likely
// to be missing at start (local mounts already precede every default-dependency
// service, and a management API that still cannot read its certificate retries
// in the background); ExecStartPre is
// "-"prefixed so a broken hand-edited config logs but does not block the web UI
// from coming up to fix it; SupplementaryGroups=audio grants /dev/snd without
// running as root; ProtectSystem=strict makes the filesystem read-only except
// the config dir and state dir listed in ReadWritePaths. Device and
// address-family restriction is deliberately left out: it can silently break
// ALSA capture or mDNS interface enumeration and needs validation on real
// hardware first. CPUWeight=1000 (the default is 100) gives the appliance its
// CPU share before other system services, since the encoder drops audio when it
// is kept short on a single core board; it ranks system services against each
// other only (a login session competes with all of them as one group), and a
// system without the cpu controller ignores it.
const unitTemplate = `[Unit]
Description=BirdNET-Go remote microphone appliance
Documentation=https://github.com/tphakala/birdnet-go-remote-mic
After=network-online.target sound.target remote-fs.target
Wants=network-online.target

[Service]
Type=simple
User={{.User}}
Group={{.Group}}
SupplementaryGroups=audio
Environment=` + ConfigEnv + `={{.ConfigPath}}
ExecStartPre=-{{.BinPath}} serve --check --cert-dir={{.StateDir}}
ExecStart={{.BinPath}} serve --cert-dir={{.StateDir}}
# Restart on any exit, including the clean exit a UI-initiated or self-update
# restart makes; on-failure would leave the appliance stopped after one.
Restart=always
RestartSec=5
CPUWeight=1000
WorkingDirectory={{.StateDir}}
NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true
PrivateTmp=true
ReadWritePaths={{.ConfigDir}} {{.StateDir}}

[Install]
WantedBy=multi-user.target
`

// unitTemplateV030 is the appliance unit v0.3.0 to v0.5.0 installed (see
// unitTemplateV010).
const unitTemplateV030 = `[Unit]
Description=BirdNET-Go remote microphone appliance
Documentation=https://github.com/tphakala/birdnet-go-remote-mic
After=network-online.target sound.target remote-fs.target
Wants=network-online.target

[Service]
Type=simple
User={{.User}}
Group={{.Group}}
SupplementaryGroups=audio
Environment=` + ConfigEnv + `={{.ConfigPath}}
ExecStartPre=-{{.BinPath}} serve --check --cert-dir={{.StateDir}}
ExecStart={{.BinPath}} serve --cert-dir={{.StateDir}}
# Restart on any exit, including the clean exit a UI-initiated or self-update
# restart makes; on-failure would leave the appliance stopped after one.
Restart=always
RestartSec=5
WorkingDirectory={{.StateDir}}
NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true
PrivateTmp=true
ReadWritePaths={{.ConfigDir}} {{.StateDir}}

[Install]
WantedBy=multi-user.target
`

// unitTemplateV010 is the appliance unit v0.1.0 and v0.2.0 installed. A
// released template stays here after it changes: InstalledSpec accepts an
// installed unit only when it renders byte for byte from one of them, and
// self-updated appliances keep the unit their original install wrote.
const unitTemplateV010 = `[Unit]
Description=BirdNET-Go remote microphone appliance
Documentation=https://github.com/tphakala/birdnet-go-remote-mic
After=network-online.target sound.target
Wants=network-online.target

[Service]
Type=simple
User={{.User}}
Group={{.Group}}
SupplementaryGroups=audio
Environment=` + ConfigEnv + `={{.ConfigPath}}
ExecStartPre=-{{.BinPath}} serve --check --cert-dir={{.StateDir}}
ExecStart={{.BinPath}} serve --cert-dir={{.StateDir}}
# Restart on any exit, including the clean exit a UI-initiated or self-update
# restart makes; on-failure would leave the appliance stopped after one.
Restart=always
RestartSec=5
WorkingDirectory={{.StateDir}}
NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true
PrivateTmp=true
ReadWritePaths={{.ConfigDir}} {{.StateDir}}

[Install]
WantedBy=multi-user.target
`

// releasedUnitTexts holds every appliance unit template a release has
// installed, the current one first.
var releasedUnitTexts = []string{unitTemplate, unitTemplateV030, unitTemplateV010}

// hiddenDirs lists the directories the released units hide from the service,
// by the setting that hides them (systemd.exec(5)). It is the union over
// releasedUnitTexts, since an installed appliance keeps its unit for good.
// TestHiddenDirsMatchReleasedUnits fails until a row covers any ProtectHome=,
// PrivateTmp=, InaccessiblePaths= or TemporaryFileSystem= line a released
// template has. Every directory here also lies in privateDirs, and no two
// overlap, so the order HiddenDir visits them in does not matter.
var hiddenDirs = map[string][]string{
	"ProtectHome=true": {dirHome, dirRoot, "/run/user"},
	"PrivateTmp=true":  {dirTmp, dirVarTmp},
}

// HiddenDir reports the directory the installed service cannot see that path
// is or lies under, if any. It is lexical: it resolves no links and touches
// no filesystem, so a caller bounding its filesystem access can still call it.
// It predicts for the released units; SandboxHiddenDir reads whether this
// process's own sandbox covers the directory.
func HiddenDir(path string) (dir string, ok bool) {
	for _, dirs := range hiddenDirs {
		for _, d := range dirs {
			if within(path, d) {
				return d, true
			}
		}
	}
	return "", false
}

// parseReleased parses each released template text.
func parseReleased(texts []string) []*template.Template {
	out := make([]*template.Template, len(texts))
	for i, text := range texts {
		out[i] = template.Must(template.New(fmt.Sprintf("unit-%d", i)).Parse(text))
	}
	return out
}

// updatePathTemplate starts the root updater when the appliance writes an
// update request into the staging directory, and when an install journal is
// found beside the binary (an update cut off by a power loss or a kill, which
// the updater rolls back on its next start, even after a reboot). Nothing
// listens and nothing runs until then; the updater claims the request by
// renaming it and removes the journal whatever the outcome, so the unit does
// not start it again for the same one.
const updatePathTemplate = `[Unit]
Description=Watch for a staged remote-mic update
Documentation=https://github.com/tphakala/birdnet-go-remote-mic

[Path]
PathExists={{.RequestPath}}
PathExists={{.BinPath}}.pending
Unit=` + UpdateServiceUnit + `

[Install]
WantedBy=multi-user.target
`

// updateServiceTemplate is the root updater: it verifies the staged release
// itself (against the keys in the installed binary), swaps the binary,
// restarts the appliance and rolls back when the new version does not come
// up. It needs no network, and may write only the binary's directory and the
// state directory; restarting the appliance goes through systemd's own
// socket, which PrivateNetwork does not affect. The start limit keeps a
// request or journal the updater somehow cannot clear from restarting it in a
// tight loop, yet leaves room for an operator's retries; service install
// resets it, so re-running install revives a path unit that hit it.
//
// Beyond the filesystem and network limits it blocks what an updater never
// does: kernel tunables, modules, logs and clock, cgroup writes, personality
// and realtime changes, setuid files, namespaces, and every socket family but
// AF_UNIX (systemctl reaches systemd over one).
//
// Self-updated appliances keep the units their install wrote, so every later
// release is started by this ExecStart line: its subcommand and flags are a
// contract between versions (see AGENTS.md, Releases). The same holds for the
// settings above: every later release's apply-update and version invocations
// run under them, and only service install renders them again.
const updateServiceTemplate = `[Unit]
Description=Install a staged remote-mic update
Documentation=https://github.com/tphakala/birdnet-go-remote-mic
StartLimitIntervalSec=10min
StartLimitBurst=10

[Service]
Type=oneshot
ExecStart={{.BinPath}} service apply-update --bin-path={{.BinPath}} --state-dir={{.StateDir}}
TimeoutStartSec=10min
NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true
PrivateTmp=true
PrivateNetwork=true
ProtectKernelTunables=true
ProtectKernelModules=true
ProtectKernelLogs=true
ProtectControlGroups=true
ProtectClock=true
LockPersonality=true
RestrictRealtime=true
RestrictSUIDSGID=true
RestrictNamespaces=true
RestrictAddressFamilies=AF_UNIX
ReadWritePaths={{.BinDir}} {{.StateDir}}
`

// The templates are parsed once at package init; their text is a compile-time
// constant, so a parse failure is a programming error and panicking is correct.
var (
	unitTmpl = template.Must(template.New("unit").Parse(unitTemplate))
	// releasedUnitTmpls parses releasedUnitTexts, in the same order.
	releasedUnitTmpls = parseReleased(releasedUnitTexts)
	updatePathTmpl    = template.Must(template.New("update-path").Parse(updatePathTemplate))
	updateServiceTmpl = template.Must(template.New("update-service").Parse(updateServiceTemplate))
)

// unitData is the flattened view the template renders from, with ConfigDir
// derived from ConfigPath so the template stays free of path logic.
type unitData struct {
	User, Group, BinPath, BinDir, ConfigPath, ConfigDir, StateDir, RequestPath string
}

// Render fills in the systemd unit for s. It applies defaults and validates
// first, so a caller that passes a partial or bad spec gets a clear error
// rather than a malformed unit.
func Render(s ServiceSpec) ([]byte, error) {
	return render(unitTmpl, s)
}

// RenderUpdater fills in the root updater's path and service units for s.
func RenderUpdater(s ServiceSpec) (pathUnit, serviceUnit []byte, err error) {
	if pathUnit, err = render(updatePathTmpl, s); err != nil {
		return nil, nil, err
	}
	if serviceUnit, err = render(updateServiceTmpl, s); err != nil {
		return nil, nil, err
	}
	return pathUnit, serviceUnit, nil
}

func render(tmpl *template.Template, s ServiceSpec) ([]byte, error) {
	s = s.withDefaults()
	if err := s.Validate(); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, unitData{
		User:        s.User,
		Group:       s.User, // the service user's primary group takes its name
		BinPath:     s.BinPath,
		BinDir:      filepath.Dir(s.BinPath),
		ConfigPath:  s.ConfigPath,
		ConfigDir:   s.ConfigDir(),
		StateDir:    s.StateDir,
		RequestPath: filepath.Join(s.UpdateDir(), update.RequestFile),
	}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
