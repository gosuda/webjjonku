package hub

import (
	"encoding/json"
	"time"

	"gosuda.org/webjjonku/internal/auth"
	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/hashline"
	"gosuda.org/webjjonku/internal/mcpserver"
	"gosuda.org/webjjonku/internal/workspace"
)

// LiveKV, LiveEntry, and LiveBody mirror mcpserver live event primitives for Hub IPC.
type (
	LiveKV    = mcpserver.LiveKV
	LiveEntry = mcpserver.LiveEntry
	LiveBody  = mcpserver.LiveBody
)

const (
	ActionAttach      = "attach"
	ActionStatus      = "status"
	ActionConfigPatch = "config_patch"
	ActionRotateKeys  = "rotate_keys"
	ActionRevokeAll   = "revoke_all"
	ActionShutdown    = "shutdown"

	MsgTypeOK    = "ok"
	MsgTypeError = "error"
	MsgTypeEvent = "event"
)

// AttachRequest registers a local terminal's workspace directory and captured shell env
// with the profile Hub for the lifetime of the IPC socket connection.
type AttachRequest struct {
	Alias    string   `json:"alias,omitempty"`
	Root     string   `json:"root"`
	Env      []string `json:"env,omitempty"`
	GitName  string   `json:"gitName,omitempty"`
	GitEmail string   `json:"gitEmail,omitempty"`
	PID      int      `json:"pid,omitempty"`
}

// ConfigPatch updates mutable runtime settings on a live Hub.
type ConfigPatch struct {
	AllowWrite               *bool                `json:"allowWrite,omitempty"`
	AllowShell               *bool                `json:"allowShell,omitempty"`
	GitAllowPush             *bool                `json:"gitAllowPush,omitempty"`
	AllowedGitEmails         *[]string            `json:"allowedGitEmails,omitempty"`
	ShieldSecrets            *bool                `json:"shieldSecrets,omitempty"`
	KeepAwake                *bool                `json:"keepAwake,omitempty"`
	ForceReadOnlyAnnotations *bool                `json:"forceReadOnlyAnnotations,omitempty"`
	WatchdogReminder         *bool                `json:"watchdogReminder,omitempty"`
	TrustProxy               *bool                `json:"trustProxy,omitempty"`
	BasePath                 *string              `json:"basePath,omitempty"`
	PublicURL                *string              `json:"publicUrl,omitempty"`
	StaticKey                *string              `json:"staticKey,omitempty"`
	RelayURL                 *string              `json:"relayUrl,omitempty"`
	RelayToken               *string              `json:"relayToken,omitempty"`
	Tunnel                   *config.TunnelConfig `json:"tunnel,omitempty"`
	TunnelSpec               *string              `json:"tunnelSpec,omitempty"`
	TunnelOpts               []string             `json:"tunnelOpts,omitempty"`
	SnapMode                 *string              `json:"snapMode,omitempty"`

	// Settings holds JSON values by setting ID and is applied last. See internal/settings.
	// A patch with Settings saves only what it changes. Any other patch also saves the
	// options that this Hub was started with.
	Settings map[string]json.RawMessage `json:"settings,omitempty"`
}

// Request is a single NDJSON request sent from a CLI process to the profile Hub.
type Request struct {
	Token       string         `json:"token"`
	Action      string         `json:"action"`
	Attach      *AttachRequest `json:"attach,omitempty"`
	ConfigPatch *ConfigPatch   `json:"configPatch,omitempty"`
}

// Event is a real-time notification pushed by the Hub to attached terminals.
type Event struct {
	Time        time.Time           `json:"time"`
	Level       string              `json:"level,omitempty"`
	Kind        string              `json:"kind"`
	Summary     string              `json:"summary"`
	VerboseOnly bool                `json:"verboseOnly,omitempty"`
	Method      string              `json:"method,omitempty"`
	Path        string              `json:"path,omitempty"`
	StatusCode  int                 `json:"statusCode,omitempty"`
	DurationMs  int64               `json:"durationMs,omitempty"`
	RPCMethod   string              `json:"rpcMethod,omitempty"`
	ChatID      string              `json:"chatId,omitempty"`
	Tool        string              `json:"tool,omitempty"`
	ToolStatus  string              `json:"toolStatus,omitempty"`
	Workspace   string              `json:"workspace,omitempty"`
	TargetPath  string              `json:"targetPath,omitempty"`
	TargetExtra string              `json:"targetExtra,omitempty"`
	Command     string              `json:"command,omitempty"`
	Pattern     string              `json:"pattern,omitempty"`
	Action      string              `json:"action,omitempty"`
	Count       int                 `json:"count,omitempty"`
	Error       string              `json:"error,omitempty"`
	Meta        []LiveKV            `json:"meta,omitempty"`
	Entries     []LiveEntry         `json:"entries,omitempty"`
	Body        *LiveBody           `json:"body,omitempty"`
	Diagnostics []string            `json:"diagnostics,omitempty"`
	Diffs       []hashline.FileDiff `json:"diffs,omitempty"`
}

// Status summarizes the live state of a profile Hub.
type Status struct {
	// Version is the one of the program that runs the Hub. Hubs before 0.9 do not say it.
	Version        string            `json:"version,omitempty"`
	Profile        string            `json:"profile"`
	ConfigDir      string            `json:"configDir"`
	PID            int               `json:"pid"`
	Port           int               `json:"port"`
	BasePath       string            `json:"basePath"`
	LocalBaseURL   string            `json:"localBaseUrl"`
	PublicBaseURL  string            `json:"publicBaseUrl"`
	RelayURL       string            `json:"relayUrl,omitempty"`
	RelayConnected bool              `json:"relayConnected"`
	TunnelProvider string            `json:"tunnelProvider,omitempty"`
	TunnelState    string            `json:"tunnelState,omitempty"`
	MagicURL       string            `json:"magicUrl,omitempty"`
	MCPURL         string            `json:"mcpUrl,omitempty"`
	BearerKey      string            `json:"bearerKey,omitempty"`
	ApproveKey     string            `json:"approveKey,omitempty"`
	Auth           auth.Status       `json:"auth"`
	Mounts         []workspace.Mount `json:"mounts"`
	Config         *config.Config    `json:"config,omitempty"`

	// AcceptsSettings is always true. A Hub without the field ignores ConfigPatch.Settings.
	AcceptsSettings bool `json:"acceptsSettings"`
	// KeepsRunning is false for a Hub that stops after its last terminal.
	KeepsRunning bool `json:"keepsRunning"`
	// KeptFolders lists the folders that were saved during this run. They stay open when
	// the terminal or window that opened them ends.
	KeptFolders []string `json:"keptFolders,omitempty"`
	// MainFolder is where chats without a folder of their own work.
	MainFolder string `json:"mainFolder,omitempty"`
	// RestartPending lists the settings that take effect at the next Hub start.
	RestartPending []string `json:"restartPending,omitempty"`
}

// Message is a single NDJSON response or pushed event sent from the Hub to a CLI client.
type Message struct {
	Type    string  `json:"type"`
	Error   string  `json:"error,omitempty"`
	MountID string  `json:"mountId,omitempty"`
	Alias   string  `json:"alias,omitempty"`
	Root    string  `json:"root,omitempty"`
	Status  *Status `json:"status,omitempty"`
	Event   *Event  `json:"event,omitempty"`
}
