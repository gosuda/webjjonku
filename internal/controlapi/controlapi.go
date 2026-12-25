// Package controlapi is the contract between the control panel and the program that
// controls the Hub. It also builds for js/wasm, where the browser runs the panel.
package controlapi

import (
	"context"
	"encoding/json"
	"time"

	"gosuda.org/webjjonku/internal/settings"
)

// API is everything that the control panel can read or do. An empty profile name
// means the default profile. Every method returns *Error for an expected problem.
type API interface {
	State(ctx context.Context, profile string) (State, error)
	// Save changes settings by ID, all or none. It returns CodeConfirmationRequired
	// with the new risks that are not in confirmed, and then changes nothing.
	Save(ctx context.Context, profile string, values map[string]json.RawMessage, confirmed []settings.Risk) (SaveResult, error)
	// Undo returns every setting that one save changed to its value before that save.
	Undo(ctx context.Context, profile, undoID string) (SaveResult, error)
	Secrets(ctx context.Context, profile string) (Secrets, error)

	StartHub(ctx context.Context, profile string) error
	StopHub(ctx context.Context, profile string) error
	// RestartHub returns CodeConfirmationRequired and leaves the Hub running if the saved
	// settings open access that the running Hub does not give, unless confirmed.
	RestartHub(ctx context.Context, profile string, confirmed []settings.Risk) error

	// Attach opens a folder until this process ends. Like Save, it returns
	// CodeConfirmationRequired before it shares the whole home folder.
	Attach(ctx context.Context, profile, path, alias string, confirmed []settings.Risk) (Folder, error)
	Detach(ctx context.Context, profile, mountID string) error

	RotateKeys(ctx context.Context, profile string) error
	RevokeTokens(ctx context.Context, profile string) error

	Doctor(ctx context.Context, profile string) (Doctor, error)
	Failures(ctx context.Context, profile, class string) ([]Failure, error)
	CreateProfile(ctx context.Context, name string, restricted bool) error
	ListDirs(ctx context.Context, path string) (DirList, error)
	SetLanguage(ctx context.Context, lang string) error
	// SetAutoStart chooses whether the control panel starts this Hub when it opens.
	SetAutoStart(ctx context.Context, profile string, on bool) error

	// LookForUpdate asks the official project for its newest version, and InstallUpdate puts
	// that version in the place of this program. State.Update has the result of both.
	LookForUpdate(ctx context.Context) error
	InstallUpdate(ctx context.Context, version string) error
}

// Phase is the state of one profile's Hub.
type Phase string

const (
	PhaseOffline  Phase = "offline"
	PhaseStarting Phase = "starting"
	PhaseRunning  Phase = "running"
	PhaseStopping Phase = "stopping"
)

// State is a snapshot of one profile. It holds no secret value.
type State struct {
	Profile   string    `json:"profile"`
	Profiles  []Profile `json:"profiles"`
	ConfigDir string    `json:"configDir"`
	Version   string    `json:"version"`
	Platform  string    `json:"platform"` // GOOS of the computer that runs the Hub
	HomeDir   string    `json:"homeDir,omitempty"`
	Language  string    `json:"language,omitempty"` // saved choice, or empty
	Update    Update    `json:"update"`

	Phase     Phase `json:"phase"`
	AutoStart bool  `json:"autoStart"` // the control panel starts this Hub when it opens
	// StartProblem is why the last start failed, until a Hub runs or a setting changes.
	StartProblem *Error `json:"startProblem,omitempty"`
	// NoAnswer is why a Hub that runs tells nothing. The rest of the state is then the one
	// of a stopped Hub, with the PID of the running one.
	NoAnswer string `json:"noAnswer,omitempty"`
	// ConfigError is set when config.json cannot be read. Values is then empty, unless a
	// Hub runs. Nothing can be saved until the file is correct.
	ConfigError *Error `json:"configError,omitempty"`
	// Values holds each setting's JSON value by ID, or a SecretValue for a secret. While a
	// Hub runs these are its values, except for the saved folders and the main folder,
	// which come from config.json. Folders lists what is open now.
	Values         map[string]json.RawMessage `json:"values,omitempty"`
	RestartPending []string                   `json:"restartPending,omitempty"`
	// StartOverrides lists the settings whose value in the running Hub differs from
	// config.json, usually because its start command changed them for one run. A save does
	// not make them permanent, and a restart drops them.
	StartOverrides []string `json:"startOverrides,omitempty"`
	// RestartRisks lists what the saved settings open and the running Hub does not.
	RestartRisks []settings.Risk `json:"restartRisks,omitempty"`

	PID       int      `json:"pid,omitempty"`
	Port      int      `json:"port,omitempty"`
	LocalURL  string   `json:"localUrl,omitempty"`
	PublicURL string   `json:"publicUrl,omitempty"`
	MCPURL    string   `json:"mcpUrl,omitempty"`
	Tunnel    Tunnel   `json:"tunnel"`
	SignIn    SignIn   `json:"signIn"`
	Folders   []Folder `json:"folders,omitempty"`
	// Credentials names the credential variables that an attached folder receives.
	Credentials []string `json:"credentials,omitempty"`
}

// SecretValue replaces the value of a secret setting in State.
type SecretValue struct {
	Set bool `json:"set"`
}

// Owned tells what one profile loses when the program that attached its folders ends.
type Owned struct {
	Profile string
	Folders []string // paths that detach
	Hub     bool     // the program started this Hub, which keeps running
	Ends    bool     // the Hub stops then, if no terminal uses it
	Unsure  bool     // the Hub does not tell whether it stops: it is older, or does not answer
}

// Profile is one saved profile, its folders, and what apps may do in them.
type Profile struct {
	Name    string   `json:"name"`
	Running bool     `json:"running"`
	Write   bool     `json:"write"`
	Shell   bool     `json:"shell"`
	Push    bool     `json:"push"`
	Folders []Folder `json:"folders,omitempty"`
	// Unreadable is true if the settings file does not load. Nothing else is known then.
	Unreadable bool `json:"unreadable,omitempty"`
	// Outdated is true if a restart of its running Hub starts a newer version.
	Outdated bool `json:"outdated,omitempty"`
}

// UpdateStep is how far the control panel is with a newer version of itself.
type UpdateStep string

const (
	UpdateUnknown    UpdateStep = ""           // nobody has looked, or the last look failed
	UpdateLooking    UpdateStep = "looking"    // it asks now
	UpdateNone       UpdateStep = "none"       // this is the newest version
	UpdateNoNumber   UpdateStep = "no_number"  // this program does not know its own version
	UpdateNoFile     UpdateStep = "no_file"    // the newer version has no file for this computer
	UpdateReady      UpdateStep = "ready"      // the newer version can be installed
	UpdateInstalling UpdateStep = "installing" // it is on its way
	UpdateInstalled  UpdateStep = "installed"  // the next start of this program uses it
)

// Update is what the control panel knows about a newer version of itself.
type Update struct {
	Step    UpdateStep `json:"step,omitempty"`
	Version string     `json:"version,omitempty"` // the newest official version
	// Page describes that version. ByHand is true if only the person can install it, from there.
	Page    string `json:"page,omitempty"`
	ByHand  bool   `json:"byHand,omitempty"`
	Problem *Error `json:"problem,omitempty"` // why the last look or installation failed
}

// Tunnel is the outside connection of a running Hub.
type Tunnel struct {
	Provider  string `json:"provider,omitempty"`
	State     string `json:"state,omitempty"`
	Connected bool   `json:"connected"`
	Relay     string `json:"relay,omitempty"` // the server in use
	// Problem is the newest recorded reason while the connection does not work.
	Problem string `json:"problem,omitempty"`
}

// SignIn lists the sign-in methods in effect and how much they are used.
type SignIn struct {
	MagicLink bool `json:"magicLink"`
	Bearer    bool `json:"bearer"`
	OAuth     bool `json:"oauth"`
	PinnedKey bool `json:"pinnedKey"`
	// Clients is the number of apps that the approval page let in. It is nil if the Hub does
	// not run, or if it is an older version that does not count them.
	Clients *int `json:"clients,omitempty"`
}

// Source tells who can detach a folder.
type Source string

const (
	SourceMine  Source = "mine"  // attached by this control panel
	SourceSaved Source = "saved" // in the settings, open while the Hub runs
	SourceRun   Source = "run"   // attached at the start of this Hub, and not in the settings
	SourceOther Source = "other" // attached by a terminal or another control panel
)

// Folder is a directory that connected apps can use, or a saved one that is not open.
type Folder struct {
	MountID  string `json:"mountId,omitempty"` // empty while the folder is not open
	Alias    string `json:"alias"`
	Path     string `json:"path"`
	GitEmail string `json:"gitEmail,omitempty"`
	Source   Source `json:"source"`
	// Saved is the entry of the saved folders that this folder comes from, or empty.
	Saved string `json:"saved,omitempty"`
	// CommitsBlocked is set if the Git email is missing or not in the list of allowed ones.
	CommitsBlocked bool `json:"commitsBlocked,omitempty"`
	// Missing is set for a saved folder that is not on this computer now.
	Missing bool `json:"missing,omitempty"`
}

// SaveResult reports a finished save.
type SaveResult struct {
	Changed []string `json:"changed,omitempty"`
	// Pending lists the changed settings that take effect at the next Hub start.
	Pending []string `json:"pending,omitempty"`
	// UndoID is empty if the change replaced a value from State.StartOverrides that the
	// running Hub uses at once.
	UndoID string `json:"undoId,omitempty"`
}

// Secrets holds the connection secrets and saved secret settings of one profile.
type Secrets struct {
	// Ready is false until the first Hub start creates the keys.
	Ready      bool              `json:"ready"`
	MagicURL   string            `json:"magicUrl,omitempty"`
	BearerKey  string            `json:"bearerKey,omitempty"`
	ApproveKey string            `json:"approveKey,omitempty"`
	Settings   map[string]string `json:"settings,omitempty"`
}

// Doctor is the result of a health check.
type Doctor struct {
	Healthy bool    `json:"healthy"`
	Checks  []Check `json:"checks"`
}

// Check is one line of a health check. Name is a fixed word such as "git" or "hub".
type Check struct {
	Name     string `json:"name"`
	OK       bool   `json:"ok"`
	Optional bool   `json:"optional,omitempty"`
	Detail   string `json:"detail,omitempty"`
}

// Failure is one recorded product failure, with everything that `webjjonku failures` shows.
type Failure struct {
	ID          string    `json:"id"`
	Time        time.Time `json:"time"`
	Class       string    `json:"class"`
	Component   string    `json:"component,omitempty"`
	Tool        string    `json:"tool,omitempty"`
	CallID      string    `json:"callId,omitempty"`
	ChatID      string    `json:"chatId,omitempty"`
	Version     string    `json:"version,omitempty"`
	System      string    `json:"system,omitempty"`
	Fingerprint string    `json:"fingerprint,omitempty"`
	Message     string    `json:"message"`
	Detail      string    `json:"detail,omitempty"`
	Args        string    `json:"args,omitempty"`
	Stack       []string  `json:"stack,omitempty"`
}

// DirList is the content of one directory, for choosing a folder in a browser.
type DirList struct {
	Path      string     `json:"path"`
	Parent    string     `json:"parent,omitempty"`
	Dirs      []DirEntry `json:"dirs"`
	Truncated bool       `json:"truncated,omitempty"`
}

// DirEntry is one directory.
type DirEntry struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

// Code tells the control panel which explanation to show.
type Code string

const (
	CodeInvalidValue         Code = "invalid_value"
	CodeConfirmationRequired Code = "confirmation_required"
	CodePortInUse            Code = "port_in_use"
	CodeFolderMissing        Code = "folder_missing"
	CodeMainFolder           Code = "main_folder"
	CodeConfigInvalid        Code = "config_invalid"
	CodeHubStartFailed       Code = "hub_start_failed"
	CodeHubOutdated          Code = "hub_outdated"
	CodeStaticKeyPinned      Code = "static_key_pinned"
	CodeUndoExpired          Code = "undo_expired"
	CodeProfileExists        Code = "profile_exists"
	CodeProfileName          Code = "profile_name"
	CodeNotFound             Code = "not_found"
	CodeUpdateLook           Code = "update_look"
	CodeUpdateFailed         Code = "update_failed"
	CodeUpdateFolder         Code = "update_folder"
	CodeInternal             Code = "internal"
)

// Codes returns every code, so that tests can require an explanation for each one.
func Codes() []Code {
	return []Code{
		CodeInvalidValue, CodeConfirmationRequired, CodePortInUse, CodeFolderMissing, CodeMainFolder,
		CodeConfigInvalid, CodeHubStartFailed, CodeHubOutdated, CodeStaticKeyPinned, CodeUndoExpired,
		CodeProfileExists, CodeProfileName, CodeNotFound, CodeUpdateLook, CodeUpdateFailed,
		CodeUpdateFolder, CodeInternal,
	}
}

// Error is an expected problem. Message is the technical reason, for a details line.
type Error struct {
	Code    Code            `json:"code"`
	Message string          `json:"message,omitempty"`
	Field   string          `json:"field,omitempty"`
	Risks   []settings.Risk `json:"risks,omitempty"`
	// Suggestion is a value that would work, such as a free port.
	Suggestion string `json:"suggestion,omitempty"`
}

func (e *Error) Error() string {
	if e.Message == "" {
		return string(e.Code)
	}
	return string(e.Code) + ": " + e.Message
}
