package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

type Config struct {
	Version int      `yaml:"version"`
	Server  Server   `yaml:"server"`
	Budgets Budgets  `yaml:"budgets"`
	Entries []*Entry `yaml:"entries"`

	// Path is the file this config was loaded from (not serialized).
	Path string `yaml:"-"`
}

type Server struct {
	Listen string `yaml:"listen"`
	Token  string `yaml:"token"`
	// Label is a human name for this machine ("main-box", "m64", ...). It shows
	// up in the WebUI so several devices are told apart at a glance.
	Label      string `yaml:"label"`
	StateDir   string `yaml:"state_dir"`
	ScriptsDir string `yaml:"scripts_dir"`

	// FileToken is the token as written in the YAML, and TokenSource says
	// where the effective token came from ("config", "env", ".env", "").
	// They are never serialized: a token that came from the environment must
	// not be written back into the config file.
	FileToken   string `yaml:"-"`
	TokenSource string `yaml:"-"`
}

type Budgets struct {
	VRAMReserveMB int    `yaml:"vram_reserve_mb"`
	RAMReserveMB  int    `yaml:"ram_reserve_mb"`
	MaxStarting   int    `yaml:"max_starting"`
	OnNoFit       string `yaml:"on_no_fit"`
	QueueTimeoutS int    `yaml:"queue_timeout"`
	TTLDefaultS   int    `yaml:"ttl_default"`

	// SecondaryMinFreeMB is the VRAM headroom a secondary GPU entry must
	// leave free after it starts (default 600MB, 0 = use the default).
	// Secondaries (embedding, reranking, TTS, …) usually have a fallback
	// channel in one-api, so refusing one when the card gets tight is cheap;
	// starving a resident primary of decode-time headroom is not. The floor
	// only applies when free-memory telemetry is available; primaries are
	// never bound by it.
	SecondaryMinFreeMB int `yaml:"secondary_min_free_mb"`

	// SerializeUnknownGPU keeps two GPU entries whose memory has not been
	// measured from starting together (safety default: true).
	SerializeUnknownGPU *bool `yaml:"serialize_unknown_gpu,omitempty"`
}

// SerializeUnknownGPUOn reports the effective value (default true).
func (b Budgets) SerializeUnknownGPUOn() bool {
	return b.SerializeUnknownGPU == nil || *b.SerializeUnknownGPU
}

type Ready struct {
	Type    string `yaml:"type"` // http | tcp | log | sleep | none
	Path    string `yaml:"path"`
	Pattern string `yaml:"pattern"`
	Seconds int    `yaml:"seconds"`
	Timeout int    `yaml:"timeout"` // seconds, total readiness budget
}

type Resources struct {
	VRAMMB int `yaml:"vram_mb"`
	RAMMB  int `yaml:"ram_mb"`
}

type Stop struct {
	GraceS int    `yaml:"grace_s"`
	Hook   string `yaml:"hook"`
}

type Entry struct {
	ID      string   `yaml:"id"`
	Name    string   `yaml:"name,omitempty"`
	Aliases []string `yaml:"aliases,omitempty"`
	Script  string   `yaml:"script"`
	Args    []string `yaml:"args,omitempty"`
	Env     []string `yaml:"env,omitempty"`
	Cwd     string   `yaml:"cwd,omitempty"`
	Mode    string   `yaml:"mode,omitempty"` // server | job (job reserved for P3)
	Host    string   `yaml:"host,omitempty"`
	Port    int      `yaml:"port,omitempty"`
	// UpstreamModel rewrites the request's `model` field before proxying.
	// Useful when a client (DeskSpirit, one-api, ...) uses a friendly name
	// that the model server itself does not accept.
	UpstreamModel string    `yaml:"upstream_model,omitempty"`
	Ready         Ready     `yaml:"ready,omitempty"`
	TTL           *int      `yaml:"ttl,omitempty"`
	Placement     string    `yaml:"placement,omitempty"`
	Resources     Resources `yaml:"resources,omitempty"`
	ManualRes     bool      `yaml:"manual_resources,omitempty"`
	Exclusive     bool      `yaml:"exclusive,omitempty"`
	Evictable     *bool     `yaml:"evictable,omitempty"`
	EvictOthers   *bool     `yaml:"evict_others,omitempty"`
	OnNoFit       string    `yaml:"on_no_fit,omitempty"`
	// MaxInflight caps how many requests may be forwarded to this entry's
	// model server at the same time. 0 = unlimited (legacy behaviour). Set it
	// to 1 for a serial llama.cpp server: a request that arrives while the
	// server is busy is then answered immediately with 503 + Retry-After +
	// code "deck_busy" instead of queueing inside the model server until the
	// caller (one-api) times out. one-api treats "deck_busy" as a capacity
	// signal and fails over to another channel without penalizing this one.
	MaxInflight int  `yaml:"max_inflight,omitempty"`
	Pinned      bool `yaml:"pinned,omitempty"`
	Priority    int  `yaml:"priority,omitempty"`
	// Tier separates the workloads that own the GPU (primary, typically the
	// LLM) from the ones that use whatever VRAM is left (secondary: TTS,
	// embedding, reranker). A secondary request never evicts a primary entry
	// unless that primary allows it via EvictAfterIdleS.
	Tier string `yaml:"tier,omitempty"`
	// EvictAfterIdleS is an optional idle limit for a primary entry: after
	// this many seconds without a request it may be unloaded (and evicted by
	// a secondary request). 0 means never; pinned entries are kept warm.
	EvictAfterIdleS int      `yaml:"evict_after_idle_s,omitempty"`
	TogetherWith    []string `yaml:"together_with,omitempty"`
	MutexWith       []string `yaml:"mutex_with,omitempty"`
	Tags            []string `yaml:"tags,omitempty"`
	Stop            Stop     `yaml:"stop,omitempty"`
}

// DisplayName returns Name, falling back to ID.
func (e *Entry) DisplayName() string {
	if e.Name != "" {
		return e.Name
	}
	return e.ID
}

func (e *Entry) HostOr() string {
	if e.Host == "" {
		return "127.0.0.1"
	}
	return e.Host
}

func (e *Entry) BaseURL() string {
	return fmt.Sprintf("http://%s:%d", e.HostOr(), e.Port)
}

// EvictableOK reports whether the entry may be evicted (default true).
func (e *Entry) EvictableOK() bool {
	return e.Evictable == nil || *e.Evictable
}

// EvictOthersOK reports whether this entry may evict other idle entries to
// make room for itself (default true).
func (e *Entry) EvictOthersOK() bool {
	return e.EvictOthers == nil || *e.EvictOthers
}

// TTLSeconds resolves the effective idle TTL. 0 means "never unload".
func (e *Entry) TTLSeconds(def int) int {
	if e.TTL == nil {
		return def
	}
	return *e.TTL
}

// TierOr returns the effective tier: entries without an explicit tier are
// primary, which keeps existing configs behaving as before.
func (e *Entry) TierOr() string {
	if e.Tier == "" {
		return "primary"
	}
	return e.Tier
}

// IsSecondary reports whether this entry is secondary (may not evict primary).
func (e *Entry) IsSecondary() bool { return e.TierOr() == "secondary" }

func (e *Entry) StopGrace() int {
	if e.Stop.GraceS <= 0 {
		return 10
	}
	return e.Stop.GraceS
}

// ResolveToken determines the effective access token and remembers where it
// came from. Order: the YAML value, then $DECK_TOKEN.
//
// The project folder's .env is *not* read here: the deployment layer (systemd
// EnvironmentFile=, start-termux.sh) puts the token into the environment, so
// a second deck instance on the same machine is never surprised by it.
func (c *Config) ResolveToken() {
	c.Server.FileToken = c.Server.Token
	switch {
	case c.Server.Token != "":
		c.Server.TokenSource = "config"
		return
	}
	if t := strings.TrimSpace(os.Getenv("DECK_TOKEN")); t != "" {
		c.Server.Token = t
		c.Server.TokenSource = "env"
		return
	}
	c.Server.Token = ""
	c.Server.TokenSource = ""
}

// EnvFileToken reads DECK_TOKEN from the .env next to the deck binary — the
// project folder of the device. It is the per-device source of truth that the
// deployment layer feeds into the environment.
func EnvFileToken() (token, path string) {
	exe, err := os.Executable()
	if err != nil {
		return "", ""
	}
	path = filepath.Join(filepath.Dir(exe), ".env")
	b, err := os.ReadFile(path)
	if err != nil {
		return "", path
	}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if ok && strings.TrimSpace(k) == "DECK_TOKEN" {
			return strings.Trim(strings.TrimSpace(v), `"'`), path
		}
	}
	return "", path
}

func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	if err := yaml.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	c.Path = path
	c.Normalize()
	c.ResolveToken()
	if err := c.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &c, nil
}

func (c *Config) Normalize() {
	if c.Server.Listen == "" {
		// Every interface by default: a fixed IP breaks the moment the DHCP
		// lease changes or a Tailscale address shows up.
		c.Server.Listen = "0.0.0.0:12688"
	}
	if c.Server.StateDir == "" {
		home, _ := os.UserHomeDir()
		c.Server.StateDir = filepath.Join(home, ".local", "state", "modeldeck")
	}
	c.Server.StateDir = expandHome(c.Server.StateDir)
	if c.Budgets.OnNoFit == "" {
		c.Budgets.OnNoFit = "queue"
	}
	if c.Budgets.QueueTimeoutS == 0 {
		c.Budgets.QueueTimeoutS = 120
	}
	if c.Budgets.MaxStarting == 0 {
		c.Budgets.MaxStarting = 2
	}
	if c.Budgets.TTLDefaultS == 0 {
		c.Budgets.TTLDefaultS = 300
	}
	if c.Budgets.SecondaryMinFreeMB == 0 {
		c.Budgets.SecondaryMinFreeMB = 600
	}
	for _, e := range c.Entries {
		e.Normalize()
	}
}

// Normalize fills in the defaults of a single entry. It is idempotent.
func (e *Entry) Normalize() {
	if e.Mode == "" {
		e.Mode = "server"
	}
	if e.Host == "" {
		e.Host = "127.0.0.1"
	}
	if e.Placement == "" {
		e.Placement = "gpu"
	}
	if e.Ready.Type == "" {
		if e.Port > 0 {
			e.Ready.Type = "tcp"
		} else {
			e.Ready.Type = "none"
		}
	}
	if e.Ready.Timeout <= 0 {
		e.Ready.Timeout = 300
	}
	if e.Ready.Path == "" {
		e.Ready.Path = "/health"
	}
	if e.Script != "" {
		e.Script = expandHome(e.Script)
	}
	if e.Cwd != "" {
		e.Cwd = expandHome(e.Cwd)
	}
}

func (c *Config) Validate() error {
	seenID := map[string]bool{}
	seenModel := map[string]string{}
	seenPort := map[int]string{}
	for _, e := range c.Entries {
		if e.ID == "" {
			return fmt.Errorf("entry with empty id")
		}
		if seenID[e.ID] {
			return fmt.Errorf("duplicate entry id %q", e.ID)
		}
		seenID[e.ID] = true
		switch e.Mode {
		case "server", "job":
		default:
			return fmt.Errorf("entry %q: invalid mode %q", e.ID, e.Mode)
		}
		if e.Mode == "server" {
			if e.Port < 1 || e.Port > 65535 {
				return fmt.Errorf("entry %q: invalid port %d", e.ID, e.Port)
			}
			if prev, ok := seenPort[e.Port]; ok {
				// Same port across entries is legal (they are mutually
				// exclusive by lane), but warn via no error. Keep a note.
				_ = prev
			}
			seenPort[e.Port] = e.ID
		}
		if e.Script == "" {
			return fmt.Errorf("entry %q: script is required", e.ID)
		}
		switch e.Ready.Type {
		case "http", "tcp", "log", "sleep", "none":
		default:
			return fmt.Errorf("entry %q: invalid ready.type %q", e.ID, e.Ready.Type)
		}
		if e.Ready.Type == "log" && e.Ready.Pattern == "" {
			return fmt.Errorf("entry %q: ready.type=log requires pattern", e.ID)
		}
		if e.TTL != nil && *e.TTL < 0 {
			return fmt.Errorf("entry %q: ttl must be >= 0", e.ID)
		}
		switch e.OnNoFit {
		case "", "queue", "reject":
		default:
			return fmt.Errorf("entry %q: on_no_fit must be queue or reject, got %q", e.ID, e.OnNoFit)
		}
		switch e.Tier {
		case "", "primary", "secondary":
		default:
			return fmt.Errorf("entry %q: tier must be primary or secondary, got %q", e.ID, e.Tier)
		}
		if e.EvictAfterIdleS < 0 {
			return fmt.Errorf("entry %q: evict_after_idle_s must be >= 0", e.ID)
		}
		if e.MaxInflight < 0 {
			return fmt.Errorf("entry %q: max_inflight must be >= 0", e.ID)
		}
		models := append([]string{e.ID}, e.Aliases...)
		for _, m := range models {
			if m == "" {
				continue
			}
			if owner, ok := seenModel[m]; ok && owner != e.ID {
				return fmt.Errorf("model name %q used by both %q and %q", m, owner, e.ID)
			}
			seenModel[m] = e.ID
		}
	}
	switch c.Budgets.OnNoFit {
	case "queue", "reject":
	default:
		return fmt.Errorf("budgets.on_no_fit must be queue or reject, got %q", c.Budgets.OnNoFit)
	}
	if c.Budgets.SecondaryMinFreeMB < 0 {
		return fmt.Errorf("budgets.secondary_min_free_mb must be >= 0 (0 = default %d)", 600)
	}
	return nil
}

// ExpandHome expands a leading "~" to the user's home directory.
func ExpandHome(p string) string { return expandHome(p) }

func expandHome(p string) string {
	if p == "" {
		return p
	}
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err == nil {
			if p == "~" {
				return home
			}
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

// Clone returns a deep copy of the entry.
func (e *Entry) Clone() *Entry {
	c := *e
	c.Aliases = append([]string(nil), e.Aliases...)
	c.Args = append([]string(nil), e.Args...)
	c.Env = append([]string(nil), e.Env...)
	c.TogetherWith = append([]string(nil), e.TogetherWith...)
	c.MutexWith = append([]string(nil), e.MutexWith...)
	c.Tags = append([]string(nil), e.Tags...)
	if e.TTL != nil {
		v := *e.TTL
		c.TTL = &v
	}
	if e.Evictable != nil {
		v := *e.Evictable
		c.Evictable = &v
	}
	if e.EvictOthers != nil {
		v := *e.EvictOthers
		c.EvictOthers = &v
	}
	return &c
}

// Save writes the config atomically, keeping a .bak copy of the previous file.
//
// This rewrites the whole file, so hand-written comments are lost. Use
// SaveEntries when the file was edited by hand and the comments should stay.
func Save(path string, c *Config) error {
	if path == "" {
		return fmt.Errorf("config path is empty")
	}
	c.Normalize()
	out := *c
	out.Server = fileServer(c)
	b, err := yaml.Marshal(&out)
	if err != nil {
		return err
	}
	return writeFileAtomic(path, b)
}

// fileServer returns the server block as it should appear in the file. A token
// that came from the environment or from .env stays there: only the value
// that was actually in the YAML goes back into the file.
func fileServer(c *Config) Server {
	srv := c.Server
	if srv.FileToken != "" {
		srv.Token = srv.FileToken
	} else if srv.TokenSource != "" {
		srv.Token = ""
	}
	return srv
}

// WriteEntryFile writes a single entry as YAML (used for the trash).
func WriteEntryFile(path string, e *Entry) error {
	b, err := yaml.Marshal(e)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o644)
}
