// Package state is the contract between nixlxc's backend (package main: the
// repo, local settings, Proxmox, Proton Pass) and its terminal UI (package
// tui). It holds plain data and two interfaces, and imports nothing else from
// this module.
//
// Three rules shape everything here:
//
//  1. Reading never changes anything. Every snapshot method is read-only on
//     the repo, this machine, Proxmox, the NAS and Proton Pass.
//  2. Every change is a Plan first. A Plan lists exactly what would happen;
//     nothing happens until the user accepts it and the UI calls Plan.Run.
//     The one exception is SaveSecret: a value the user typed for a field is
//     stored when they press enter, so nothing typed is ever lost.
//  3. No secret value is ever part of a snapshot. Values only travel from the
//     UI to the backend (a token, a new field value), never back.
package state

import (
	"context"
	"errors"
	"io"
	"os/exec"
	"time"
)

// Tri is a yes/no answer that may not be known (not checked yet, or the
// check itself failed).
type Tri int

const (
	Unknown Tri = iota
	Yes
	No
)

// ErrCancelled: the user backed out. Never shown as a failure.
var ErrCancelled = errors.New("cancelled")

// LoginNeeded is returned (wrapped) by a read when SSH to Node can't log in
// without asking something: a password, or whether to trust a host key. The
// UI then offers Backend.Connect, which hands the terminal to ssh.
type LoginNeeded struct {
	Node   string // cluster node name, or the entry node's address before its name is known
	Reason string // one plain sentence
}

func (e *LoginNeeded) Error() string { return e.Reason }

// --- the repo ---------------------------------------------------------------

// Inventory is what the repo says should exist. Local and fast: no network.
type Inventory struct {
	RepoRoot string
	Hosts    []HostSpec // every deployable host, sorted by name
	NASApps  []string   // every NAS app any host mounts, sorted
}

type HostSpec struct {
	Name     string
	Cores    string
	Memory   string // MiB
	Disk     string // GiB
	Storage  string
	Template string
	NAS      []NASUse // NAS datasets container.conf mounts into it
	Services []string // secret templates rendered for it, common ones included
	// Tailnet: it joins the tailnet (TAILNET in container.conf). TailnetOnly:
	// its service can only be reached there.
	Tailnet     bool
	TailnetOnly bool
	// Offline: it is on the certificate network only (OFFLINE), so it can't
	// be on the tailnet.
	Offline bool
	// TailnetName: its machine name there. WebPort: where port 80 on the
	// tailnet leads, "" for nowhere.
	TailnetName string
	WebPort     string
}

// NASUse: one NAS dataset mounted into a host's container.
type NASUse struct {
	Host     string
	App      string
	NodePath string // /mnt/nas/<app>
	Path     string // where it appears inside the container
	ReadOnly bool
}

// --- local settings -----------------------------------------------------------

// Settings are the per-machine settings (the config file). They identify the
// user's infrastructure, so the UI may show them but nothing may write them
// anywhere except through SaveSettings.
type Settings struct {
	Path          string // the file, for display
	Exists        bool
	PVEHost       string
	NASServer     string
	NASExportBase string
	NFSOptions    string
	// NASPaths: custom export path per app (keyed by the app's repo name).
	// An app that isn't here uses NASExportBase/<app>.
	NASPaths map[string]string
	// StaleOverrides: custom paths in the file for apps no host uses, named
	// by their setting key as the file has it (NAS_PATH_<APP>; the app's
	// own spelling can't be told from it, so they are not in NASPaths).
	// Shown as a warning. SaveSettings keeps the ones still listed here and
	// drops the others.
	StaleOverrides []string

	// The optional Proxmox API, for cluster reads only (Backend.Cluster).
	// With a token set, the cluster view loads over HTTPS with that
	// read-only token and needs no root SSH login. Everything that changes
	// a node or enters a container still uses SSH.
	//
	// APIURL: the API address, https://host[:port]. Empty means
	// APIURLDefault, which the backend fills in for display (https://
	// PVEHost:8006) and ignores on save.
	APIURL        string
	APIURLDefault string
	// APITokenID: the token's full ID, user@realm!name. Not secret.
	APITokenID string
	// APITokenSet: a token secret is stored. The secret itself never
	// leaves the backend.
	APITokenSet bool
	// APITokenSecret is input only: a new secret to store on SaveSettings.
	// Settings() always leaves it empty; empty on save keeps the stored
	// secret.
	APITokenSecret string
	// APITokenClear is input only: SaveSettings removes the stored token
	// (ID and secret), and cluster reads go back to SSH.
	APITokenClear bool
	// APIFingerprint: the pinned SHA-256 fingerprint of the API's TLS
	// certificate, AA:BB:... (64 hex digits; colons optional on input).
	// Empty: the certificate must be signed by a CA this machine trusts.
	APIFingerprint string
}

// Field names used in FieldError.Field.
const (
	FieldPVEHost       = "PVE_HOST"
	FieldNASServer     = "NAS_SERVER"
	FieldNASExportBase = "NAS_EXPORT_BASE"
	FieldNFSOptions    = "NFS_OPTIONS"
	// A custom path is FieldNASPathPrefix + the app name.
	FieldNASPathPrefix = "NAS_PATH:"

	FieldAPIURL         = "PVE_API_URL"
	FieldAPITokenID     = "PVE_API_TOKEN_ID"
	FieldAPITokenSecret = "PVE_API_TOKEN_SECRET"
	FieldAPIFingerprint = "PVE_API_FINGERPRINT"
)

type FieldError struct {
	Field   string
	Message string // one plain sentence saying what a valid value looks like
}

// --- the cluster ------------------------------------------------------------

type ClusterSnapshot struct {
	At        time.Time
	EntryNode string
	Nodes     []Node
	Hosts     []HostState // one per Inventory host, same order
	// Transport: how this snapshot was read (or, with an error, how the
	// read was tried). A failed API read never falls back to SSH.
	Transport Transport
	// TransportNote: something worth knowing about the read, in plain
	// sentences (for example why no node is marked as the entry node, or
	// the API failure). Empty when there is nothing to say.
	TransportNote string
}

// Transport: how cluster reads reach Proxmox.
type Transport string

const (
	TransportSSH Transport = "ssh" // root SSH to the entry node, pvesh there
	TransportAPI Transport = "api" // the Proxmox HTTPS API with a read-only token
)

// APIErrorKind says what went wrong with the Proxmox API.
type APIErrorKind int

const (
	APIFailed              APIErrorKind = iota // anything else (an unexpected reply)
	APIUnreachable                             // no connection, or no answer in time
	APIUntrusted                               // no fingerprint pinned, and no trusted CA signed the certificate
	APIFingerprintMismatch                     // the certificate doesn't match the pinned fingerprint
	APIUnauthorized                            // the token was rejected (wrong, deleted, expired, user disabled)
	APIForbidden                               // the token lacks a privilege
)

// APIError is returned (wrapped) by Cluster when the API is configured and
// fails. Reason is plain sentences: what is wrong and what to do. For
// APIUntrusted and APIFingerprintMismatch nothing was sent to the server:
// the token only goes to a server whose certificate passed verification.
type APIError struct {
	Kind   APIErrorKind
	URL    string
	Reason string
}

func (e *APIError) Error() string { return e.Reason }

// APIProbe: what APIBackend.ProbeAPI found at the API address.
type APIProbe struct {
	URL string
	// Fingerprint: SHA-256 of the certificate the server presented, as
	// AA:BB:..., for the user to compare with the node's own before pinning.
	// Empty when no TLS connection could be made.
	Fingerprint string
	Subject     string
	Issuer      string
	NotAfter    time.Time
	// Pinned: a fingerprint is pinned and Fingerprint matches it.
	// SystemTrusted: no pin, and a CA this machine trusts signed it for
	// this host name. When neither, the token was not sent.
	Pinned        bool
	SystemTrusted bool
	// TokenChecked: the token was sent and the server answered. TokenOK:
	// the token works and has everything cluster reads need.
	TokenChecked bool
	TokenOK      bool
	// Problem: what is wrong and what to do, in plain sentences, or "".
	Problem string
}

// APIBackend is implemented by the backend in addition to Backend.
type APIBackend interface {
	// APITokenHelp: how to create a dedicated read-only API token with the
	// least privileges, and how to read the certificate fingerprint to pin
	// (several lines).
	APITokenHelp() string
	// ProbeAPI checks the API with s, which may be unsaved settings (an
	// empty APITokenSecret uses the stored one). It reports the certificate
	// the server presented whether or not it is trusted, and sends the
	// token only when the certificate passed verification. A nil error
	// with Problem set is the normal way to report a problem.
	ProbeAPI(ctx context.Context, s Settings) (APIProbe, error)
}

type Node struct {
	Name   string
	Online bool
	Entry  bool
}

// HostState: where a repo host stands in the cluster.
type HostState struct {
	Name     string
	Deployed bool
	// Conflict is set when more than one container carries this name. The
	// host can't be acted on until that's cleaned up in Proxmox.
	Conflict string
	VMID     string
	Node     string
	Status   string // Proxmox's word: running, stopped, ...
	// Mounts: one per NASUse of the host, saying whether the deployed
	// container actually has that mount point configured.
	Mounts []MountState
}

type MountState struct {
	NASUse
	Attached Tri // Unknown when not deployed or not readable
}

// HostServices: what listens in a running container, and the settings it was
// built with.
type HostServices struct {
	Host  string
	Ports []OpenPort // the reachable ones first, then by number
	// Recorded: the container says what it was built with. Older ones don't,
	// until they are updated.
	Recorded    bool
	TailnetName string
	WebPort     string
}

// OpenPort: one port something listens on.
type OpenPort struct {
	Proto   string // tcp or udp
	Port    int
	Process string // the program's name
	Unit    string // its systemd service, "" if none
	What    string // the service's description
	Reach   Reach
}

// Reach: where a port can be reached from.
type Reach int

const (
	ReachInside     Reach = iota // only from inside the container
	ReachTailnet                 // from the tailnet
	ReachEverywhere              // from the local network too
)

// HostSettings: what can be changed about a host in its container.conf.
type HostSettings struct {
	Tailnet     bool
	TailnetName string // "" means the host's own name
	WebPort     string // "" means port 80 leads nowhere
}

// HostSaved: how far saving them got. The file is always written.
type HostSaved struct {
	Changed   bool
	Committed bool
	Pushed    bool
	Problem   string // why it was not committed or not pushed
}

// Field names of HostSettings used in FieldError.Field.
const (
	FieldTailnetName = "TAILNET_NAME"
	FieldWebPort     = "WEB_PORT"
)

// TailnetState of one running container.
type TailnetState struct {
	Host   string
	Joined Tri
	State  string // tailscaled's BackendState, as reported
	Name   string // its tailnet DNS name when joined
}

// --- the NAS ----------------------------------------------------------------

type NASSnapshot struct {
	At         time.Time
	Configured bool // a NAS address and base path are set
	Server     string
	Options    string
	Nodes      []Node
	Apps       []NASApp
	// ExportsNote says why Exported is Unknown for every app, when it is
	// (for example: the NAS doesn't answer export queries).
	ExportsNote string
}

// NASApp: one data source the repo expects, on all three systems: the NAS
// (is it exported?), each Proxmox node (is it mounted, with its marker?) and
// the containers that use it (see ClusterSnapshot.Hosts[].Mounts).
type NASApp struct {
	Name     string
	Export   string // path on the NAS
	Custom   bool   // Export is a custom path, not base/<app>
	Exported Tri    // the NAS lists this export
	UsedBy   []NASUse
	Nodes    []NASNodeState // one per online node, same order as NASSnapshot.Nodes
}

type UnitState int

const (
	UnitUnknown UnitState = iota
	UnitMissing           // no mount unit installed on the node
	UnitStale             // installed, but for other settings than the current ones
	UnitCurrent
)

type NASNodeState struct {
	Node    string
	Checked bool // false: the node wasn't reached; see Problem / NeedsLogin
	// NeedsLogin: ssh to this node needs Backend.Connect first.
	NeedsLogin bool
	Problem    string // why it wasn't checked, or what's wrong, in one sentence
	Unit       UnitState
	Mounted    bool
	// Source is what is actually mounted there (server:/path). SourceMatches
	// is false when that isn't the export the settings name.
	Source        string
	SourceMatches bool
	Marker        Tri // the .nas marker is visible at the mount's root
}

// --- secrets ----------------------------------------------------------------

// Role: what a Proton Pass session may do. A browser login is an Editor.
type Role string

const (
	NoRole Role = ""
	Viewer Role = "viewer" // reads items: audit, deploy, rotate
	Editor Role = "editor" // also creates and deletes items
)

type ItemState int

const (
	ItemUnchecked ItemState = iota // not audited (no session yet)
	ItemOK
	ItemMissing   // the item doesn't exist
	ItemDuplicate // several items share the title
	ItemIssues    // exists, but something needs attention
)

type FieldState int

const (
	FieldUnchecked FieldState = iota
	FieldOK
	FieldMissing     // no value (or the item is missing)
	FieldPlaceholder // a known placeholder value; fine for a first deploy
	FieldNotHidden   // has a value, but stored in a visible field type
	FieldUnknown     // can't be told (duplicate items)
)

// ItemAudit: one Proton Pass item a secret template reads. It never holds a
// value.
type ItemAudit struct {
	Vault    string
	Item     string
	Service  string
	Template string   // repo-relative path of the template
	Common   bool     // from secrets/common: every host gets it
	UsedBy   []string // hosts it is rendered for
	State    ItemState
	Fields   []FieldAudit
	Stale    []string // fields on the item the template doesn't use
	Issues   []string // need action
	Notes    []string // worth knowing
	// DuplicateIDs: the item IDs, when State is ItemDuplicate.
	DuplicateIDs []string
}

type FieldAudit struct {
	Name        string
	What        string // what the value is
	GetIt       string // where to get it
	CanGenerate bool   // a random value is valid here
	// FromCertsTab: it has to match a certificate, so only the Certs tab can
	// make it. SaveSecret refuses a value for it.
	FromCertsTab bool
	State        FieldState
}

// SecretWrite: store fields of one item. Fields not named keep their current
// value; the backend reads those itself, right when it writes. With no fields
// the item is stored again as it is, which makes every field hidden.
type SecretWrite struct {
	Vault  string
	Item   string
	Fields map[string]FieldInput
}

// FieldInput: Generate asks the backend for a random value; otherwise Value
// is stored as typed.
type FieldInput struct {
	Generate bool
	Value    string
}

// --- changes ----------------------------------------------------------------

// Plan is a change that hasn't happened. Building one only reads. The UI
// shows it and calls Run once the user accepts.
type Plan struct {
	Title   string // "Deploy immich on pve1"
	Summary string // a sentence or two on what this does and whether it's safe to repeat
	Steps   []PlanStep
	// Warnings don't stop the plan. Blockers do: Run must not be offered,
	// and each one says what to fix first.
	Warnings []string
	Blockers []string
	// NeedsRole: the Proton Pass session Run needs. The UI gets one (asking
	// for a token) before calling Run.
	NeedsRole Role
	// Run carries it out, reporting through p. It returns ErrCancelled if
	// ctx is cancelled or the user backs out of a question. A nil Run means
	// there is nothing to do.
	Run func(ctx context.Context, p Progress) error
}

type PlanStep struct {
	Target      string // the node, host or item it touches
	Action      string // short verb phrase: "Install the mount unit"
	Detail      string
	Destructive bool // deletes or replaces something that can't be brought back
}

// Progress receives what a running plan is doing. Safe to call from any
// goroutine.
type Progress interface {
	Step(title string) // a new stage began; the previous one finished
	Info(line string)
	Warn(line string)
	// Output is for the raw output of long commands (a rebuild's log).
	Output() io.Writer
}

// Prompt is a question a running plan has to ask.
type Prompt struct {
	Title    string
	Help     string // may be several lines
	Hidden   bool   // a secret: never echoed
	Optional bool   // an empty answer is allowed
}

// Frontend is what the backend needs from whoever is driving it. The UI
// implements it; so does plain line mode.
type Frontend interface {
	// RunInTerminal gives cmd the real terminal until it exits, for programs
	// that ask their own questions there (ssh asking for a password or about
	// a host key). why is one sentence telling the user what's about to ask.
	RunInTerminal(cmd *exec.Cmd, why string) error
	// Ask puts a question to the user while a plan runs.
	Ask(ctx context.Context, q Prompt) (string, error)
}

// Backend is everything the UI can see and do. Reads may be called from
// several goroutines at once; the backend serialises what it has to. At most
// one Plan.Run is in flight at a time.
type Backend interface {
	Attach(Frontend)

	Inventory() (Inventory, error)
	Settings() (Settings, error)
	// SaveSettings validates and saves. Field errors mean nothing was saved.
	SaveSettings(Settings) ([]FieldError, error)

	// Cluster reads the nodes and every host's container. It never asks
	// anything: when ssh would have to, it returns a *LoginNeeded.
	Cluster(ctx context.Context) (ClusterSnapshot, error)
	// Connect logs in to a node through the Frontend's terminal ("" is the
	// entry node). Only ever called because the user asked.
	Connect(ctx context.Context, node string) error
	Tailnet(ctx context.Context, host string) (TailnetState, error)
	// Services lists the ports open in a running container. Only reads.
	Services(ctx context.Context, host string) (HostServices, error)
	// SaveHost writes the settings to the host's container.conf and commits
	// that file, and pushes the branch when asked to. Field errors mean
	// nothing was saved. The container only changes with PlanUpdate.
	SaveHost(ctx context.Context, host string, s HostSettings, push bool) (HostSaved, []FieldError, error)
	// NAS checks every app on the NAS and on every online node. A node that
	// needs a login is reported in its NASNodeState, not as an error.
	NAS(ctx context.Context) (NASSnapshot, error)

	// SecretsInventory: every item the templates read, all ItemUnchecked.
	// Local, no session needed.
	SecretsInventory() ([]ItemAudit, error)
	Session() Role
	// PassCLILogin: pass-cli itself is logged in on this computer, outside
	// nixlxc, which never uses that login.
	PassCLILogin() bool
	// TokenHelp: how to get a token with that role (several lines).
	TokenHelp(Role) string
	// LoginWeb logs in with the browser, through the Frontend's terminal, and
	// replaces any current session with one that can read and write. Only ever
	// called because the user asked.
	LoginWeb(ctx context.Context) error
	// Login does it with an access token instead.
	Login(ctx context.Context, role Role, token string) error
	Logout()
	// AuditSecrets checks every item. Needs a session.
	AuditSecrets(ctx context.Context) ([]ItemAudit, error)
	// SaveSecret stores the given fields of one item right away, checks that
	// they read back, and returns the item's new state. Fields that aren't
	// given keep their value, or stay missing. Needs an Editor session.
	SaveSecret(ctx context.Context, w SecretWrite) (ItemAudit, error)

	PlanDeploy(ctx context.Context, hosts []string, node string) (Plan, error)
	PlanRotate(ctx context.Context, host string) (Plan, error)
	PlanJoin(ctx context.Context, host string, force bool) (Plan, error)
	// PlanUpdate: switch a running container to the repo's configuration and
	// add mount points it lacks.
	PlanUpdate(ctx context.Context, host string) (Plan, error)
	// PlanNAS: install or repair the mounts on every online node and create
	// missing markers. apps empty means all of them.
	PlanNAS(ctx context.Context, apps []string) (Plan, error)
}
