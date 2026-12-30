// ---
// relationships:
//   implements: configuration
//   references: menagerie
// ---

// Package config reads the Menagerie configuration document.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/distribution/reference"
	"gopkg.in/yaml.v3"

	"github.com/wyrd-company/menagerie/backend/internal/alerts"
	"github.com/wyrd-company/menagerie/backend/internal/auth"
	"github.com/wyrd-company/menagerie/backend/internal/githubapp"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/registrycreds"
	"github.com/wyrd-company/menagerie/backend/internal/wyrwood"
	"github.com/wyrd-company/menagerie/backend/internal/xolotl"
)

// DefaultPath is where the workspace service looks for its configuration
// when no path is given.
const DefaultPath = "/etc/menagerie/config.yml"

// Default values for optional fields.
const (
	DefaultListen           = ":8080"
	DefaultTemplateSocket   = "/run/menagerie/template.sock"
	DefaultHookRunnerSocket = "/run/menagerie/hook-runner.sock"
	DefaultCandidateFolder  = "/var/lib/menagerie/candidates"
)

// Config is the Menagerie configuration document. Its keys decide which roles the process has;
// see IsController and IsAgent.
type Config struct {
	roles roles

	// Listen is the HTTP listen address of the workspace service.
	Listen string `yaml:"listen"`
	// Agents lets the agents of other hosts connect. Absent, there is no host but this one.
	Agents *Agents `yaml:"agents"`
	// Controller is the controller of an agent alone. Beside OIDC the agent belongs to the
	// controller in its own process.
	Controller *Controller `yaml:"controller"`
	// WorkspaceRoot is the folder whose direct child folders are the
	// workspaces, unless their names start with a dot. It has the same path
	// in the container and on the host.
	WorkspaceRoot string `yaml:"workspace-root"`
	// WorkspaceRepository is the backup repository of earlier releases,
	// which every workspace backed up to. It is read only by the first-start
	// backup repository import, which takes it over once; backup
	// repositories are registered in the interface.
	WorkspaceRepository string `yaml:"workspace-repository"`
	// WyrwoodDirectory is the Wyrwood consumer directory that holds the
	// SSH agent socket.
	WyrwoodDirectory string `yaml:"wyrwood-directory"`
	// OIDC names the identity provider and client.
	OIDC OIDC `yaml:"oidc"`
	// TemplateService locates the internal template service.
	TemplateService TemplateService `yaml:"template-service"`
	// RegistryCredentials names the OpenBao secrets that hold container
	// registry credentials. Absent, every registry is anonymous.
	RegistryCredentials *RegistryCredentials `yaml:"registry-credentials"`
	// LocalEnv names the variables of Menagerie's own environment that a
	// devcontainer definition may read through ${localEnv:NAME}. Absent,
	// a definition reads none.
	LocalEnv []string `yaml:"local-env"`
	// JobLimits limits the running time of jobs. Absent, no job has a
	// limit.
	JobLimits *JobLimits `yaml:"job-limits"`
	// Alerts names the webhook told about failed and long-running jobs.
	// Absent, no alert is sent.
	Alerts *Alerts `yaml:"alerts"`
	// RunnerImage is the image of the throwaway containers that run
	// initializeCommand and the hooks of templates without their own
	// runner image. Absent, Menagerie's own image.
	RunnerImage string `yaml:"runner-image"`
	// AutoCommit commits and backs up every idle workspace that has
	// changes, on a schedule. Absent, no commit is scheduled.
	AutoCommit *AutoCommit `yaml:"auto-commit"`
	// TemplateVersions schedules the checks of every registered template
	// for new versions. Absent, DefaultTemplateVersionsEvery.
	TemplateVersions *TemplateVersions `yaml:"template-versions"`
	// WorkspaceSocket gives each workspace's devcontainer a socket that
	// commits and backs up its own workspace. Absent, no socket.
	WorkspaceSocket *WorkspaceSocket `yaml:"workspace-socket"`
	// GitHubApp is one GitHub App, as earlier releases configured it,
	// named DefaultGitHubAppName unless it gives a name. GitHubApps lists
	// any number, each named; a configuration gives one key or the other.
	// Apps gives them together. Absent, no token is minted.
	GitHubApp  *GitHubApp  `yaml:"github-app"`
	GitHubApps []GitHubApp `yaml:"github-apps"`
	// Provisioning names the host's provisioning services. Absent, a
	// definition with a provisioning declaration cannot be provisioned.
	Provisioning *Provisioning `yaml:"provisioning"`
}

// Agents is where the controller waits for the agents of other hosts.
type Agents struct {
	// Listen is the address of the SSH listener for them. An agent that connects waits until
	// a manager approves its key.
	Listen string `yaml:"listen"`
}

func (a *Agents) validate() error {
	if a.Listen == "" {
		return errors.New("agents.listen is required")
	}
	_, port, err := net.SplitHostPort(a.Listen)
	if n, invalid := strconv.ParseUint(port, 10, 16); err != nil || invalid != nil || n == 0 {
		return errors.New("agents.listen must be an address with a port, such as :8022")
	}
	return nil
}

// Provisioning names what provisioning a workspace uses on this host.
type Provisioning struct {
	// ReadinessWait bounds each wait on a binding's status. Empty is 2m. It
	// times the host, never a person.
	ReadinessWait Duration `yaml:"readiness-wait"`
	// Wyrwood locates the controller and the operator key. Absent, no
	// declaration can be provisioned.
	Wyrwood *Wyrwood `yaml:"wyrwood"`
	// Xolotl locates the Xolotl that issues client keys. Absent, a
	// declaration with a Xolotl key cannot be provisioned.
	Xolotl *Xolotl `yaml:"xolotl"`
}

// Wyrwood locates the controller that holds bindings and selects the operator
// key Menagerie manages them with.
type Wyrwood struct {
	// Controller is the controller's ssh://host[:port].
	Controller string `yaml:"controller"`
	// HostKey is the controller's pinned SHA256 host-key fingerprint.
	HostKey string `yaml:"host-key"`
	// Agent is the name of this host's Wyrwood agent.
	Agent string `yaml:"agent"`
	// OperatorKey selects the operator key on ssh-agent.sock in the Wyrwood
	// directory, by name, public key or SHA256 fingerprint.
	OperatorKey string `yaml:"operator-key"`
}

// Xolotl locates a Xolotl and the secret that holds Menagerie's scoped key.
type Xolotl struct {
	// KeyPolicy is this host's workspace client key policy.
	KeyPolicy string `yaml:"key-policy"`
	// URL is Xolotl's http or https address.
	URL string `yaml:"url"`
	// KeySecret names the OpenBao secret whose api_key field holds the
	// scoped key, read through the vault socket in the Wyrwood directory.
	KeySecret KeySecret `yaml:"key-secret"`
}

// KeySecret names a secret in a KV version 2 mount.
type KeySecret struct {
	KVMount string `yaml:"kv-mount"`
	Path    string `yaml:"path"`
}

// GitHubApp names the GitHub App whose installation tokens Menagerie uses
// for https repository URLs on its server. The App's private key is a
// Transit key in OpenBao, used through the Wyrwood vault socket.
type GitHubApp struct {
	// Name is what a backup repository's credential calls the App: one
	// name of letters, digits, '_', '.' and '-'. Required in github-apps;
	// in github-app, absent is DefaultGitHubAppName.
	Name string `yaml:"name"`
	// AppID is the App's id.
	AppID int64 `yaml:"app-id"`
	// TransitKey is the name of the Transit key that holds the App's
	// private key.
	TransitKey string `yaml:"transit-key"`
	// Installations maps an account name to the App's installation on it.
	// A repository whose owner is not listed has its installation looked
	// up.
	Installations map[string]int64 `yaml:"installations"`
	// Server is the GitHub server's https origin. Absent,
	// githubapp.DefaultServer.
	Server string `yaml:"server"`
}

// DefaultGitHubAppName names the App of github-app when it gives no name.
const DefaultGitHubAppName = "github-app"

// Apps are the configured GitHub Apps in configuration order: the App of
// github-app, or those of github-apps.
func (c *Config) Apps() []GitHubApp {
	if c.GitHubApp != nil {
		return []GitHubApp{*c.GitHubApp}
	}
	return c.GitHubApps
}

// AutoCommit is the schedule of automatic commits.
type AutoCommit struct {
	// Every is the time between two sweeps of the workspace root; the
	// first is one interval after start-up.
	Every Duration `yaml:"every"`
}

// TemplateVersions is the schedule of the template version checks.
type TemplateVersions struct {
	// Every is the time between two version checks of every registered
	// template; the first runs at start-up.
	Every Duration `yaml:"every"`
}

// DefaultTemplateVersionsEvery is the time between two version checks when
// template-versions is absent.
const DefaultTemplateVersionsEvery = time.Hour

// TemplateVersionsEvery is the time between two version checks of every
// registered template, with its default.
func (c *Config) TemplateVersionsEvery() time.Duration {
	if c.TemplateVersions == nil {
		return DefaultTemplateVersionsEvery
	}
	return c.TemplateVersions.Every.Value()
}

// DefaultMinInterval is the workspace socket's minimum interval when none
// is given.
const DefaultMinInterval = time.Minute

// WorkspaceSocket configures the per-workspace sockets.
type WorkspaceSocket struct {
	// Folder holds one folder per workspace with its socket and client. It
	// has the same path in the container and on the host, and belongs to
	// the services' user.
	Folder string `yaml:"folder"`
	// MinInterval is the shortest time between two accepted commits of a
	// workspace through its socket: a duration, or 0 for none. Absent,
	// DefaultMinInterval.
	MinInterval Duration `yaml:"min-interval"`
}

// MinIntervalValue is the minimum interval, with its default.
func (w *WorkspaceSocket) MinIntervalValue() time.Duration {
	if w.MinInterval == "" {
		return DefaultMinInterval
	}
	return w.MinInterval.Value()
}

// Duration is a positive time span of whole hours, minutes and seconds,
// such as 2h, 45m or 1h30m. Empty is an absent field: a field given with
// no value is an error (see givenEmpty).
type Duration string

// durationPattern is the form of a Duration: units h, m and s, in that
// order, each at most once.
var durationPattern = regexp.MustCompile(`^([0-9]+h([0-9]+m)?([0-9]+s)?|[0-9]+m([0-9]+s)?|[0-9]+s)$`)

// Value is the duration; zero when empty.
func (d Duration) Value() time.Duration {
	v, _ := time.ParseDuration(string(d))
	return v
}

func (d Duration) validate(field string) error {
	if d == "" {
		return nil
	}
	if !durationPattern.MatchString(string(d)) {
		return fmt.Errorf("%s must be whole hours, minutes and seconds, such as 2h, 45m or 1h30m", field)
	}
	if v, err := time.ParseDuration(string(d)); err != nil || v <= 0 {
		return fmt.Errorf("%s must be a positive duration such as 45m", field)
	}
	return nil
}

// JobLimits are the time limits on a job's running time. Time in
// waiting-for-answers does not count.
type JobLimits struct {
	// Default limits every operation without its own limit.
	Default Duration `yaml:"default"`
	// Operations limits jobs by operation.
	Operations OperationLimits `yaml:"operations"`
	// Phases limits each stay in a phase, keyed by a name in jobs.Phases.
	Phases map[string]Duration `yaml:"phases"`
}

// OperationLimits is one optional limit per operation.
type OperationLimits struct {
	Start         Duration `yaml:"start"`
	Stop          Duration `yaml:"stop"`
	Rebuild       Duration `yaml:"rebuild"`
	Create        Duration `yaml:"create"`
	Upgrade       Duration `yaml:"upgrade"`
	ChangeAnswers Duration `yaml:"change-answers"`
	Commit        Duration `yaml:"commit"`
	// ApplyBranch limits apply-branch jobs.
	ApplyBranch   Duration `yaml:"apply-branch"`
	Delete        Duration `yaml:"delete"`
	ApplyPolicies Duration `yaml:"apply-policies"`
	MoveBackup    Duration `yaml:"move-backup"`
	RemoveCopy    Duration `yaml:"remove-copy"`
	// Move limits a move until it switches. The controller reads it, and a move without it has no
	// limit, whatever Default is: how long it takes depends on the size of the workspace.
	Move Duration `yaml:"move"`
}

// ByName maps each operation name to its limit, empty included.
func (o OperationLimits) ByName() map[string]Duration {
	return map[string]Duration{"start": o.Start, "stop": o.Stop, "rebuild": o.Rebuild, "create": o.Create, "upgrade": o.Upgrade, "change-answers": o.ChangeAnswers, "commit": o.Commit, "apply-branch": o.ApplyBranch, "delete": o.Delete, "apply-policies": o.ApplyPolicies, "move-backup": o.MoveBackup, "remove-copy": o.RemoveCopy, "move": o.Move}
}

// Alerts names the webhook that receives job alerts.
type Alerts struct {
	// Webhook is the http or https URL alerts are posted to. It can carry
	// a credential and is never logged.
	Webhook WebhookURL `yaml:"webhook"`
	// LongRunning, when given, sends one alert for a job whose running
	// time passes it.
	LongRunning Duration `yaml:"long-running"`
}

// WebhookURL is the alert webhook URL. It can carry a credential, so no
// configuration error names its value.
type WebhookURL string

// UnmarshalYAML accepts a string and refuses any other node with a fixed
// message.
func (w *WebhookURL) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.ScalarNode || n.ShortTag() != "!!str" {
		return fieldError("alerts.webhook must be an http or https URL")
	}
	*w = WebhookURL(n.Value)
	return nil
}

// OIDC names the identity provider and Menagerie's public client.
type OIDC struct {
	// Issuer is the OIDC issuer URL.
	Issuer string `yaml:"issuer"`
	// ClientID is the public client's id. The client has no secret.
	ClientID string `yaml:"client-id"`
	// RedirectURL is the redirect URI registered for the client: the
	// browser-facing origin followed by /auth/callback.
	RedirectURL string `yaml:"redirect-url"`
	// Scopes are the requested scopes; absent, openid, profile and
	// groups.
	Scopes []string `yaml:"scopes"`
}

// TemplateService locates the internal template service and the hook
// runner it calls back.
type TemplateService struct {
	// Socket is the Unix socket the template service listens on.
	Socket string `yaml:"socket"`
	// HookRunnerSocket is the Unix socket the workspace service listens on
	// for the template service's hooks.
	HookRunnerSocket string `yaml:"hook-runner-socket"`
	// CandidateFolder is the template service's temporary folder, where
	// Toha builds an upgrade's candidate and its hooks run. The hook
	// runner accepts an upgrade's hook target only inside it.
	CandidateFolder string `yaml:"candidate-folder"`
}

// RegistryCredentials names, per registry, the secret in a KV version 2
// mount that holds its credentials. OpenBao is read through the vault
// socket in the Wyrwood directory.
type RegistryCredentials struct {
	KVMount    string     `yaml:"kv-mount"`
	Registries []Registry `yaml:"registries"`
}

// Registry is one registry's credential secret.
type Registry struct {
	// Registry is the registry host, such as ghcr.io or docker.io.
	Registry string `yaml:"registry"`
	// Path is the secret's path in the KV mount.
	Path string `yaml:"path"`
}

var envNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Load reads and validates the configuration file at path.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read configuration: %w", err)
	}
	cfg, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("configuration %s: %w", path, err)
	}
	return cfg, nil
}

// Parse decodes and validates a configuration document. Unknown fields are
// errors, so a misspelled key cannot silently fall back to a default. No
// error names the value of a duration or of the alerts webhook URL: an
// anchor can share the webhook's node with any field.
func Parse(data []byte) (*Config, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var cfg Config
	if err := dec.Decode(&cfg); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("document is empty")
		}
		return nil, decodeError(data, err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New("expected a single YAML document")
	}
	var wrong []error
	cfg.roles, wrong = decideRoles(data)
	cfg.applyDefaults()
	if err := errors.Join(append(append(wrong, givenEmpty(data)...), cfg.validate())...); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// durationNodes holds the node given for each duration field, with merge
// keys applied by the decoder. A node of kind zero is a field not given.
type durationNodes struct {
	JobLimits *struct {
		Default    yaml.Node            `yaml:"default"`
		Operations map[string]yaml.Node `yaml:"operations"`
		Phases     map[string]yaml.Node `yaml:"phases"`
	} `yaml:"job-limits"`
	Alerts *struct {
		LongRunning yaml.Node `yaml:"long-running"`
	} `yaml:"alerts"`
	AutoCommit *struct {
		Every yaml.Node `yaml:"every"`
	} `yaml:"auto-commit"`
	TemplateVersions *struct {
		Every yaml.Node `yaml:"every"`
	} `yaml:"template-versions"`
	WorkspaceSocket *struct {
		MinInterval yaml.Node `yaml:"min-interval"`
	} `yaml:"workspace-socket"`
}

// givenEmpty reports the duration fields given with no value, such as
// "rebuild:", `default: ""` or an alias of an empty value. They decode as
// if absent, which would drop a limit or fall back to another without a
// word, so the nodes the decoder chose for them tell them apart.
func givenEmpty(data []byte) []error {
	var doc durationNodes
	if yaml.Unmarshal(data, &doc) != nil {
		return nil
	}
	var errs []error
	check := func(field string, n *yaml.Node) {
		n = resolved(n)
		if n.Kind == yaml.ScalarNode && (n.ShortTag() == "!!null" || n.Value == "") {
			errs = append(errs, fmt.Errorf("%s must be a duration", field))
		}
	}
	if l := doc.JobLimits; l != nil {
		check("job-limits.default", &l.Default)
		for _, group := range []struct {
			name  string
			nodes map[string]yaml.Node
		}{{"operations", l.Operations}, {"phases", l.Phases}} {
			for _, name := range slices.Sorted(maps.Keys(group.nodes)) {
				n := group.nodes[name]
				if !keyPattern.MatchString(name) {
					continue
				}
				check("job-limits."+group.name+"."+name, &n)
			}
		}
	}
	if a := doc.Alerts; a != nil {
		check("alerts.long-running", &a.LongRunning)
	}
	if a := doc.AutoCommit; a != nil {
		check("auto-commit.every", &a.Every)
	}
	if v := doc.TemplateVersions; v != nil {
		check("template-versions.every", &v.Every)
	}
	if w := doc.WorkspaceSocket; w != nil {
		check("workspace-socket.min-interval", &w.MinInterval)
	}
	return errs
}

// within reports whether path is root or inside it, lexically.
func within(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && (rel == "." || filepath.IsLocal(rel))
}

// resolved follows aliases to the node they name.
func resolved(n *yaml.Node) *yaml.Node {
	for n.Kind == yaml.AliasNode && n.Alias != nil {
		n = n.Alias
	}
	return n
}

func (c *Config) applyDefaults() {
	if c.IsController() && c.Listen == "" {
		c.Listen = DefaultListen
	}
	if !c.IsAgent() {
		return
	}
	if c.TemplateService.Socket == "" {
		c.TemplateService.Socket = DefaultTemplateSocket
	}
	if c.TemplateService.HookRunnerSocket == "" {
		c.TemplateService.HookRunnerSocket = DefaultHookRunnerSocket
	}
	if c.TemplateService.CandidateFolder == "" {
		c.TemplateService.CandidateFolder = DefaultCandidateFolder
	}
	if c.WorkspaceRoot != "" {
		c.WorkspaceRoot = filepath.Clean(c.WorkspaceRoot)
	}
	if c.GitHubApp != nil {
		if c.GitHubApp.Name == "" {
			c.GitHubApp.Name = DefaultGitHubAppName
		}
		if c.GitHubApp.Server == "" {
			c.GitHubApp.Server = githubapp.DefaultServer
		}
	}
	for i := range c.GitHubApps {
		if c.GitHubApps[i].Server == "" {
			c.GitHubApps[i].Server = githubapp.DefaultServer
		}
	}
}

func (c *Config) validate() error {
	var errs []error
	if c.IsController() {
		errs = append(errs, c.validateController()...)
	}
	if c.IsAgent() {
		errs = append(errs, c.validateAgent()...)
	}
	return errors.Join(errs...)
}

// validateController checks the controller's keys.
func (c *Config) validateController() []error {
	errs := c.OIDC.validate()
	if c.Agents != nil {
		if err := c.Agents.validate(); err != nil {
			errs = append(errs, err)
		}
	}
	if c.Alerts != nil {
		errs = append(errs, c.Alerts.validate()...)
	}
	if c.TemplateVersions != nil {
		if c.TemplateVersions.Every == "" {
			errs = append(errs, errors.New("template-versions.every is required"))
		} else if err := c.TemplateVersions.Every.validate("template-versions.every"); err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}

func (o OIDC) validate() []error {
	var errs []error
	if o.Issuer == "" {
		errs = append(errs, errors.New("oidc.issuer is required"))
	} else if err := auth.ValidateIssuer(o.Issuer); err != nil {
		errs = append(errs, fmt.Errorf("oidc.issuer %w", err))
	}
	if o.ClientID == "" {
		errs = append(errs, errors.New("oidc.client-id is required"))
	}
	if o.RedirectURL == "" {
		errs = append(errs, errors.New("oidc.redirect-url is required"))
	} else if err := auth.ValidateRedirectURL(o.RedirectURL); err != nil {
		errs = append(errs, fmt.Errorf("oidc.redirect-url %w", err))
	}
	if o.Scopes != nil && len(o.Scopes) == 0 {
		errs = append(errs, errors.New("oidc.scopes must not be empty when given"))
	} else if err := auth.ValidateScopes(o.Scopes); err != nil {
		errs = append(errs, fmt.Errorf("oidc.scopes %w", err))
	}
	return errs
}

// validateAgent checks an agent's keys.
func (c *Config) validateAgent() []error {
	var errs []error
	requireAbsolute := func(field, value string) {
		switch {
		case value == "":
			errs = append(errs, fmt.Errorf("%s is required", field))
		case !filepath.IsAbs(value):
			errs = append(errs, fmt.Errorf("%s must be an absolute path", field))
		}
	}
	requireAbsolute("workspace-root", c.WorkspaceRoot)
	requireAbsolute("wyrwood-directory", c.WyrwoodDirectory)
	if !filepath.IsAbs(c.TemplateService.Socket) {
		errs = append(errs, errors.New("template-service.socket must be an absolute path"))
	}
	if !filepath.IsAbs(c.TemplateService.HookRunnerSocket) {
		errs = append(errs, errors.New("template-service.hook-runner-socket must be an absolute path"))
	} else if filepath.Clean(c.TemplateService.HookRunnerSocket) == filepath.Clean(c.TemplateService.Socket) {
		errs = append(errs, errors.New("template-service.hook-runner-socket must differ from template-service.socket"))
	}
	if candidates := c.TemplateService.CandidateFolder; !filepath.IsAbs(candidates) || filepath.Clean(candidates) != candidates || candidates == "/" {
		errs = append(errs, errors.New("template-service.candidate-folder must be an absolute clean folder other than /"))
	} else if filepath.IsAbs(c.WorkspaceRoot) && (within(c.WorkspaceRoot, candidates) || within(candidates, c.WorkspaceRoot)) {
		errs = append(errs, errors.New("template-service.candidate-folder must be neither inside workspace-root nor contain it"))
	}
	if err := validImage(c.RunnerImage); err != nil {
		errs = append(errs, fmt.Errorf("runner-image %w", err))
	}
	if c.WorkspaceRoot == "/" {
		errs = append(errs, errors.New("workspace-root must not be the filesystem root"))
	}
	if !c.IsController() {
		errs = append(errs, c.Controller.validate()...)
	}
	if c.RegistryCredentials != nil {
		errs = append(errs, c.RegistryCredentials.validate()...)
	}
	if c.JobLimits != nil {
		errs = append(errs, c.JobLimits.validate()...)
	}
	if c.AutoCommit != nil {
		if c.AutoCommit.Every == "" {
			errs = append(errs, errors.New("auto-commit.every is required"))
		} else if err := c.AutoCommit.Every.validate("auto-commit.every"); err != nil {
			errs = append(errs, err)
		}
	}
	if c.WorkspaceSocket != nil {
		errs = append(errs, c.WorkspaceSocket.validate(c)...)
	}
	errs = append(errs, c.validateApps()...)
	if c.Provisioning != nil {
		if err := c.Provisioning.ReadinessWait.validate("provisioning.readiness-wait"); err != nil {
			errs = append(errs, err)
		}
	}
	if c.Provisioning != nil && c.Provisioning.Wyrwood != nil {
		errs = append(errs, c.Provisioning.Wyrwood.validate()...)
	}
	if c.Provisioning != nil && c.Provisioning.Xolotl != nil {
		errs = append(errs, c.Provisioning.Xolotl.validate()...)
	}
	names := map[string]int{}
	for i, name := range c.LocalEnv {
		if !envNamePattern.MatchString(name) {
			errs = append(errs, fmt.Errorf("local-env[%d] must be a variable name: letters, digits and underscores, not starting with a digit", i))
		} else if first, dup := names[name]; dup {
			errs = append(errs, fmt.Errorf("local-env[%d] names %s, as local-env[%d] does", i, name, first))
		} else {
			names[name] = i
		}
	}
	return errs
}

func (l *JobLimits) validate() []error {
	var errs []error
	if err := l.Default.validate("job-limits.default"); err != nil {
		errs = append(errs, err)
	}
	ops := l.Operations.ByName()
	for _, name := range slices.Sorted(maps.Keys(ops)) {
		if err := ops[name].validate("job-limits.operations." + name); err != nil {
			errs = append(errs, err)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(l.Phases)) {
		if !slices.Contains(jobs.Phases, name) {
			key := "job-limits.phases." + name
			if !keyPattern.MatchString(name) {
				key = "a key of job-limits.phases"
			}
			errs = append(errs, fmt.Errorf("%s is not a phase; phases are %s", key, strings.Join(jobs.Phases, ", ")))
			continue
		}
		if err := l.Phases[name].validate("job-limits.phases." + name); err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}

func (w *WorkspaceSocket) validate(c *Config) []error {
	var errs []error
	switch folder := w.Folder; {
	case folder == "":
		errs = append(errs, errors.New("workspace-socket.folder is required"))
	case !filepath.IsAbs(folder) || filepath.Clean(folder) != folder || folder == "/":
		errs = append(errs, errors.New("workspace-socket.folder must be an absolute clean folder other than /"))
	case strings.Contains(folder, ","):
		// A Compose mount is comma-separated fields.
		errs = append(errs, errors.New("workspace-socket.folder must not hold a comma"))
	default:
		for _, other := range []struct{ field, path string }{
			{"workspace-root", c.WorkspaceRoot},
			{"wyrwood-directory", c.WyrwoodDirectory},
			{"template-service.candidate-folder", c.TemplateService.CandidateFolder},
		} {
			if filepath.IsAbs(other.path) && (within(other.path, folder) || within(folder, other.path)) {
				errs = append(errs, fmt.Errorf("workspace-socket.folder must be neither inside %s nor contain it", other.field))
			}
		}
	}
	if w.MinInterval != "0" {
		if err := w.MinInterval.validate("workspace-socket.min-interval"); err != nil {
			errs = append(errs, fmt.Errorf("%w, or 0 for none", err))
		}
	}
	return errs
}

// validateApps checks github-app and github-apps: one key or the other,
// each App valid, and no name given twice. No error names a value.
func (c *Config) validateApps() []error {
	if c.GitHubApp != nil && c.GitHubApps != nil {
		return []error{errors.New("github-app and github-apps cannot both be given: list every App under github-apps")}
	}
	if c.GitHubApp != nil {
		return c.GitHubApp.validate("github-app")
	}
	var errs []error
	names := map[string]bool{}
	for i, g := range c.GitHubApps {
		field := fmt.Sprintf("github-apps[%d]", i)
		if g.Name == "" {
			errs = append(errs, fmt.Errorf("%s.name is required", field))
		} else if names[strings.ToLower(g.Name)] {
			errs = append(errs, fmt.Errorf("%s.name is the name of an earlier App; names are compared in lower case", field))
		}
		names[strings.ToLower(g.Name)] = true
		errs = append(errs, g.validate(field)...)
	}
	return errs
}

// validate checks one GitHub App, field naming it in each error. No error
// names a value.
func (g *GitHubApp) validate(field string) []error {
	var errs []error
	if g.Name != "" && !githubapp.ValidName(g.Name) {
		errs = append(errs, fmt.Errorf("%s.name must be one name: letters, digits, '_', '.' and '-', starting with a letter or digit, of at most 100 characters", field))
	}
	if g.AppID <= 0 {
		errs = append(errs, fmt.Errorf("%s.app-id must be a positive integer", field))
	}
	if g.TransitKey == "" {
		errs = append(errs, fmt.Errorf("%s.transit-key is required", field))
	} else if !githubapp.ValidTransitKey(g.TransitKey) {
		errs = append(errs, fmt.Errorf("%s.transit-key must be one Transit key name: letters, digits, '_', '.' and '-', starting with a letter or digit", field))
	}
	if err := githubapp.ValidServer(g.Server); err != nil {
		errs = append(errs, fmt.Errorf("%s.server %w", field, err))
	}
	owners := map[string]bool{}
	var badOwner, badID, twice bool
	for owner, id := range g.Installations {
		badOwner = badOwner || !githubapp.ValidOwner(owner)
		badID = badID || id <= 0
		twice = twice || owners[strings.ToLower(owner)]
		owners[strings.ToLower(owner)] = true
	}
	if badOwner {
		errs = append(errs, fmt.Errorf("%s.installations has a key that is not a GitHub account name", field))
	}
	if badID {
		errs = append(errs, fmt.Errorf("%s.installations has an installation id that is not a positive integer", field))
	}
	if twice {
		errs = append(errs, fmt.Errorf("%s.installations names one account twice; account names are compared in lower case", field))
	}
	return errs
}

func (w *Wyrwood) validate() []error {
	var errs []error
	for _, field := range []struct {
		name, value string
		valid       func(string) error
	}{
		{"controller", w.Controller, wyrwood.ValidController},
		{"host-key", w.HostKey, wyrwood.ValidHostKey},
		{"agent", w.Agent, wyrwood.ValidAgent},
		{"operator-key", w.OperatorKey, wyrwood.ValidOperatorKey},
	} {
		if field.value == "" {
			errs = append(errs, fmt.Errorf("provisioning.wyrwood.%s is required", field.name))
		} else if err := field.valid(field.value); err != nil {
			errs = append(errs, fmt.Errorf("provisioning.wyrwood.%s %w", field.name, err))
		}
	}
	return errs
}

func (x *Xolotl) validate() []error {
	var errs []error
	if x.KeyPolicy != "" && (len(x.KeyPolicy) > 63 || !regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`).MatchString(x.KeyPolicy)) {
		errs = append(errs, errors.New("provisioning.xolotl.key-policy must be 1 to 63 lowercase letters, digits, _ or -, starting with a letter or digit"))
	}
	if x.URL == "" {
		errs = append(errs, errors.New("provisioning.xolotl.url is required"))
	} else if err := xolotl.ValidURL(x.URL); err != nil {
		errs = append(errs, fmt.Errorf("provisioning.xolotl.url %w", err))
	}
	if err := validSecretPath(x.KeySecret.KVMount); err != nil {
		errs = append(errs, fmt.Errorf("provisioning.xolotl.key-secret.kv-mount %w", err))
	}
	if err := validSecretPath(x.KeySecret.Path); err != nil {
		errs = append(errs, fmt.Errorf("provisioning.xolotl.key-secret.path %w", err))
	}
	return errs
}

func (a *Alerts) validate() []error {
	var errs []error
	if a.Webhook == "" {
		errs = append(errs, errors.New("alerts.webhook is required"))
	} else if err := alerts.ValidURL(string(a.Webhook)); err != nil {
		errs = append(errs, fmt.Errorf("alerts.webhook %w", err))
	}
	if err := a.LongRunning.validate("alerts.long-running"); err != nil {
		errs = append(errs, err)
	}
	return errs
}

func (r *RegistryCredentials) validate() []error {
	var errs []error
	if err := validSecretPath(r.KVMount); err != nil {
		errs = append(errs, fmt.Errorf("registry-credentials.kv-mount %w", err))
	}
	seen := map[string]int{}
	for i, reg := range r.Registries {
		name, err := registrycreds.NormalizeRegistry(reg.Registry)
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("registry-credentials.registries[%d].registry: %w", i, err))
		default:
			if first, dup := seen[name]; dup {
				errs = append(errs, fmt.Errorf("registry-credentials.registries[%d].registry names %s, as registries[%d] does", i, name, first))
			} else {
				seen[name] = i
			}
		}
		if err := validSecretPath(reg.Path); err != nil {
			errs = append(errs, fmt.Errorf("registry-credentials.registries[%d].path %w", i, err))
		}
	}
	return errs
}

// validImage accepts an absent image or a Docker image reference, such as
// alpine:3.22 or ghcr.io/example/runner@sha256:...
func validImage(ref string) error {
	if ref == "" {
		return nil
	}
	if _, err := reference.ParseNormalizedNamed(ref); err != nil {
		return errors.New("must be an image reference such as alpine:3.22")
	}
	return nil
}

// validSecretPath accepts slash-separated OpenBao path segments without
// empty, "." or ".." segments.
func validSecretPath(p string) error {
	if p == "" {
		return errors.New("is required")
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." || strings.TrimSpace(seg) != seg {
			return fmt.Errorf("%q must be slash-separated segments without empty, \".\" or \"..\" segments or surrounding spaces", p)
		}
	}
	return nil
}
