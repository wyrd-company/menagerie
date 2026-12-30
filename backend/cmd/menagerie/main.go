// ---
// relationships:
//   implements: menagerie
//   references: configuration
// ---

// Command menagerie is the workspace service. The configuration decides which roles it has: the
// controller, which serves the interface and the workspace API, the agent, which drives the
// workspace devcontainers of its host, or both.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	dockerclient "github.com/docker/docker/client"

	"github.com/wyrd-company/menagerie/backend/internal/agent"
	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/agentstore"
	"github.com/wyrd-company/menagerie/backend/internal/alerts"
	"github.com/wyrd-company/menagerie/backend/internal/api"
	"github.com/wyrd-company/menagerie/backend/internal/auth"
	"github.com/wyrd-company/menagerie/backend/internal/backup"
	"github.com/wyrd-company/menagerie/backend/internal/backuprepos"
	"github.com/wyrd-company/menagerie/backend/internal/backups"
	"github.com/wyrd-company/menagerie/backend/internal/commits"
	"github.com/wyrd-company/menagerie/backend/internal/config"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/devcontainer"
	"github.com/wyrd-company/menagerie/backend/internal/firststart"
	"github.com/wyrd-company/menagerie/backend/internal/gitcreds"
	"github.com/wyrd-company/menagerie/backend/internal/githubapp"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/moves"
	"github.com/wyrd-company/menagerie/backend/internal/openbaokv"
	"github.com/wyrd-company/menagerie/backend/internal/provisioning"
	"github.com/wyrd-company/menagerie/backend/internal/registry"
	"github.com/wyrd-company/menagerie/backend/internal/registrycreds"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/t3code"
	"github.com/wyrd-company/menagerie/backend/internal/templatecheck"
	"github.com/wyrd-company/menagerie/backend/internal/templates"
	"github.com/wyrd-company/menagerie/backend/internal/throwaway"
	"github.com/wyrd-company/menagerie/backend/internal/workflows"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
	"github.com/wyrd-company/menagerie/backend/internal/workspacesocket"
	"github.com/wyrd-company/menagerie/backend/internal/wyrwood"
	"github.com/wyrd-company/menagerie/backend/internal/xolotl"
	"github.com/wyrd-company/menagerie/web"
)

func main() {
	configPath := flag.String("config", config.DefaultPath, "configuration file")
	printRoles := flag.Bool("print-roles", false, "print the roles that the configuration gives this process, controller and agent, and exit")
	printRoot := flag.Bool("print-workspace-root", false, "print the configured workspace root and exit")
	printWyrwood := flag.Bool("print-wyrwood-directory", false, "print the configured Wyrwood consumer directory and exit")
	flag.Parse()
	if *printRoles || *printRoot || *printWyrwood {
		if err := printConfigured(os.Stdout, *configPath, *printRoles, *printRoot, *printWyrwood); err != nil {
			fmt.Fprintln(os.Stderr, "menagerie:", err)
			os.Exit(1)
		}
		return
	}
	if err := run(*configPath); err != nil {
		fmt.Fprintln(os.Stderr, "menagerie:", err)
		os.Exit(1)
	}
}

// printConfigured writes what the image's start-up needs to know, one thing per line, from a
// configuration that loads and validates. The line of a path is empty for a process that is no
// agent. It starts no service and opens no connection.
func printConfigured(w io.Writer, configPath string, roles, root, wyrwood bool) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	if roles {
		var has []string
		if cfg.IsController() {
			has = append(has, "controller")
		}
		if cfg.IsAgent() {
			has = append(has, "agent")
		}
		fmt.Fprintln(w, strings.Join(has, " "))
	}
	for _, path := range []struct {
		print bool
		of    string
	}{{root, cfg.WorkspaceRoot}, {wyrwood, cfg.WyrwoodDirectory}} {
		if !path.print {
			continue
		}
		if path.of != "" {
			path.of = filepath.Clean(path.of)
		}
		fmt.Fprintln(w, path.of)
	}
	return nil
}

func run(configPath string) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	switch {
	case !cfg.IsAgent():
		return runController(ctx, cfg)
	case !cfg.IsController():
		return runAgent(ctx, cfg)
	}
	return runBoth(ctx, cfg)
}

// runBoth runs the controller with the agent of this host, which speak over a pipe in memory.
func runBoth(ctx context.Context, cfg *config.Config) error {
	on, err := openHost(cfg)
	if err != nil {
		return err
	}
	defer on.docker.Close()
	decided, held, err := firststart.Run(ctx, dataOptions(cfg, on))
	if err != nil {
		return err
	}
	defer decided.Close()
	defer held.Close()
	ofController, closeAlerts, err := composeController(cfg, decided)
	if err != nil {
		return err
	}
	defer closeAlerts()
	own, err := startAgent(ctx, cfg, on, held)
	if err != nil {
		return err
	}
	defer own.close()
	name, err := ownHost(ctx, held, decided, own.runtime)
	if err != nil {
		return err
	}
	hosts, disconnect, err := connectAgent(ctx, name, ofController, own.options)
	if err != nil {
		return err
	}
	defer disconnect()
	return serveManagers(ctx, cfg, decided, hosts, own.failed)
}

// runController runs the controller alone. All that it has of a host comes from the agents that
// connect to it.
func runController(ctx context.Context, cfg *config.Config) error {
	decided, err := firststart.RunController(ctx, dataOptions(cfg, onHost{}))
	if err != nil {
		return err
	}
	defer decided.Close()
	options, closeAlerts, err := composeController(cfg, decided)
	if err != nil {
		return err
	}
	defer closeAlerts()
	options.Alone = true
	if cfg.Agents == nil {
		log.Print("menagerie: agents.listen is absent and this process has no agent, so no host can connect and no workspace can be created")
	}
	connected, end := context.WithCancel(context.WithoutCancel(ctx))
	hosts, err := controller.New(connected, options)
	if err != nil {
		end()
		return err
	}
	defer func() {
		end()
		hosts.Wait()
	}()
	return serveManagers(ctx, cfg, decided, hosts, nil)
}

// runAgent runs the agent of this host for a controller elsewhere.
func runAgent(ctx context.Context, cfg *config.Config) error {
	on, err := openHost(cfg)
	if err != nil {
		return err
	}
	defer on.docker.Close()
	held, handOver, err := firststart.RunAgent(ctx, dataOptions(cfg, on))
	if err != nil {
		return err
	}
	defer held.Close()
	own, err := startAgent(ctx, cfg, on, held)
	if err != nil {
		return err
	}
	defer own.close()
	name, err := hostName(ctx, held, own.runtime, cfg.Controller.Name)
	if err != nil {
		return err
	}
	dial, err := agentsession.Enroll(agentsession.SSH{Address: cfg.Controller.HostPort(), HostKey: cfg.Controller.HostKey, Name: name}, agentsession.AgentKeyPath, log.Printf)
	if err != nil {
		return err
	}
	own.options.HandOver = handOver
	defer dialController(ctx, own.options, dial.Dial)()
	log.Printf("menagerie: this is the agent of the host %s, whose controller is at %s", name, dial.Address)
	select {
	case err := <-own.failed:
		return err
	case <-ctx.Done():
		return nil
	}
}

// onHost is what an agent works with on its host.
type onHost struct {
	root    *workspace.Root
	docker  *dockerclient.Client
	options devcontainer.Options
}

func openHost(cfg *config.Config) (on onHost, err error) {
	if on.root, err = workspace.NewRoot(cfg.WorkspaceRoot); err != nil {
		return on, err
	}
	if on.options, err = runtimeOptions(cfg); err != nil {
		return on, err
	}
	if on.docker, err = dockerclient.NewClientWithOpts(dockerclient.FromEnv, dockerclient.WithAPIVersionNegotiation()); err != nil {
		return on, fmt.Errorf("docker client: %w", err)
	}
	return on, nil
}

// hostAgent is the agent of this host, which works on its own and is ready to connect.
type hostAgent struct {
	options agent.Options
	runtime *devcontainer.Runtime
	// failed receives why a part of it stopped by itself.
	failed <-chan error
	parts  []func()
}

// close ends its parts, the last one first.
func (a *hostAgent) close() {
	for i := len(a.parts) - 1; i >= 0; i-- {
		a.parts[i]()
	}
}

// startAgent starts what the agent does by itself: scheduled commits, the workspace sockets and
// the hook runner socket. Its jobs run in ctx. When a part cannot be started those before it are
// closed.
func startAgent(ctx context.Context, cfg *config.Config, on onHost, held *agentstore.Store) (_ *hostAgent, err error) {
	own := &hostAgent{}
	defer func() {
		if err != nil {
			own.close()
		}
	}()
	root, opts := on.root, on.options
	apps, err := gitHubApps(cfg)
	if err != nil {
		return nil, err
	}
	credentials := gitCredentials(cfg, apps)
	manager := jobs.NewManager(ctx, jobs.Options{Limits: jobLimits(cfg), Place: agent.Places(held, root)})
	commitJobs := newCommits(root, held, &backups.Repositories{Credentials: credentials}, manager)
	client, err := clientPath()
	if err != nil {
		return nil, err
	}
	known, err := held.Known(ctx)
	if err != nil {
		return nil, err
	}
	sockets, err := workspaceSockets(ctx, cfg, root, known.Folders, commitJobs, client, &opts)
	if err != nil {
		return nil, err
	}
	if sockets != nil {
		own.parts = append(own.parts, sockets.Close)
	}
	parts := throwawayContainers(ctx, cfg, root, on.docker, &opts)
	own.runtime = devcontainer.New(on.docker, opts)
	hookErrors, stopHooks, err := serveHooks(ctx, cfg.TemplateService.HookRunnerSocket, parts.hooks, apps)
	if err != nil {
		return nil, err
	}
	own.failed = hookErrors
	own.parts = append(own.parts, stopHooks)
	if a := cfg.AutoCommit; a != nil {
		ticker := time.NewTicker(a.Every.Value())
		own.parts = append(own.parts, ticker.Stop)
		go commitJobs.Schedule(ctx, ticker.C, nil)
		log.Printf("menagerie: committing workspaces with changes every %s", a.Every.Value())
	}
	clients, err := provisioningClients(cfg)
	if err != nil {
		return nil, err
	}
	steps := provisioning.New(provisioning.Options{Clients: clients, Runtime: provisioning.Adapt(own.runtime), Data: held})
	records := agent.NewRecords()
	operations, interviews := hostOperations(cfg, root, held, records, credentials, steps, commitJobs, parts.hooks, parts.images)
	moved := moves.New(moves.Options{
		Root: root, Data: held, Runtime: own.runtime, Steps: func(a agentprotocol.Assignment) moves.Steps { return steps.For(a) },
		Remotes: &backups.Repositories{Credentials: credentials}, Credentials: credentials,
		Containers: parts.docker, Image: parts.images.Own, OpenCopy: records.OpenCopy,
	})
	for name, operation := range moved.Operations() {
		operations[name] = operation
	}
	own.options = agent.Options{
		Moves: moved,
		Host:  func() agentprotocol.Host { return host(cfg, root) }, HostRequests: hostRequests(cfg, root, own.runtime, clients, credentials),
		Data: held, Records: records, Containers: own.runtime.Watch, Binding: steps.Binding,
		Jobs: manager, Operations: operations, Interviews: interviews, Logf: log.Printf,
	}
	return own, nil
}

// composeController composes the controller on its data. closeAlerts gives the queued alerts
// the delivery time limit, no more, once the controller has ended.
func composeController(cfg *config.Config, decided *store.Store) (options controller.Options, closeAlerts func(), err error) {
	// It is there from the first start on, so that an operator can read its fingerprint
	// before the first agent of another host is set up.
	key, _, err := agentsession.LoadOrCreateKey(agentsession.ControllerKeyPath)
	if err != nil {
		return options, nil, err
	}
	// The last that can fail: from here on it has a worker to be closed.
	webhook, err := alertWebhook(cfg)
	if err != nil {
		return options, nil, err
	}
	options = controllerOptions(cfg, decided, webhook)
	options.HostKey = key
	return options, func() {
		if webhook != nil {
			webhook.Close()
		}
	}, nil
}

// serveManagers serves the interface and the API, and lets the agents of other hosts connect,
// until ctx ends. failed receives why something else of the process stopped, nil for nothing.
func serveManagers(ctx context.Context, cfg *config.Config, decided *store.Store, hosts *controller.Controller, failed <-chan error) error {
	versions := &registry.Registry{Data: decided, Hosts: hosts}
	handler, err := signedIn(newServer(decided, hosts, versions), cfg.OIDC)
	if err != nil {
		return err
	}
	// After the hook runner socket is served: a check of a private https template on this host
	// reaches its token through that socket's credential route.
	defer checkVersions(ctx, cfg, versions, hosts)()
	agentErrors, err := serveAgents(hosts, cfg.Agents)
	if err != nil {
		return err
	}
	httpServer := &http.Server{
		Addr:        cfg.Listen,
		Handler:     handler,
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	return serveWorkspace(ctx, httpServer, failed, agentErrors)
}

// serveWorkspace owns the HTTP listener. It ends with the first failure of the others too.
func serveWorkspace(ctx context.Context, httpServer *http.Server, failed, agentErrors <-chan error) error {
	listener, err := net.Listen("tcp", httpServer.Addr)
	if err != nil {
		return err
	}
	errc := make(chan error, 1)
	go func() { errc <- httpServer.Serve(listener) }()
	log.Printf("menagerie: listening on %s", listener.Addr())
	defer httpServer.Close()
	select {
	case err := <-errc:
		return err
	case err := <-failed:
		return err
	case err := <-agentErrors:
		return err
	case <-ctx.Done():
	}
	// Event streams end with the base context, so shutdown completes once
	// in-flight requests return. Running jobs end with the process; their
	// history is in memory only.
	if err := httpServer.Shutdown(context.Background()); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// dataOptions are what a start needs to ready the data of the roles of this process. on is the
// host, empty for a process without an agent.
func dataOptions(cfg *config.Config, on onHost) firststart.Options {
	options := firststart.Options{Controller: store.DefaultPath, Agent: agentstore.DefaultPath, Logf: log.Printf}
	if !cfg.IsAgent() {
		return options
	}
	if cfg.WorkspaceRepository != "" && !cfg.IsController() {
		log.Print("menagerie: the configuration's workspace-repository key is not read by an agent alone, but once for the data of an earlier release: the controller says where each workspace backs up to")
	} else if cfg.WorkspaceRepository != "" {
		log.Print("menagerie: the configuration's workspace-repository key is no longer read: backup repositories are registered in the interface; the first start of a single host imports it once, and a later edit imports nothing")
	}
	options.Runtime, options.Workspaces = devcontainer.New(on.docker, on.options), on.root
	options.Records, options.WorkspaceRepository = firststart.Records{Folder: firststart.DefaultRecords}, cfg.WorkspaceRepository
	if p := cfg.Provisioning; p != nil && p.Wyrwood != nil {
		options.WyrwoodAgent = p.Wyrwood.Agent
	}
	return options
}

// checkVersions checks every registered template for new versions now,
// then every template-versions.every, until ctx ends. stop ends the
// schedule's ticker.
func checkVersions(ctx context.Context, cfg *config.Config, versions *registry.Registry, hosts *controller.Controller) (stop func()) {
	ctx, stop = context.WithCancel(ctx)
	go func() {
		if err := hosts.AwaitAnyHost(ctx); err != nil {
			return
		}
		every := cfg.TemplateVersionsEvery()
		ticks := time.NewTicker(every)
		defer ticks.Stop()
		log.Printf("menagerie: checking templates for new versions now and every %s", every)
		versions.Schedule(ctx, ticks.C, log.Printf)
	}()
	return stop
}

// workspaceSockets opens the socket folder, when one is configured, with
// the client at the path client, gives the devcontainer runtime its mount,
// and creates the socket of every workspace under root, and of those known, whose folders
// can be away with a mount while their containers run. A workspace whose
// socket fails is logged; it gets its socket, or fails, at its next start
// or rebuild.
func workspaceSockets(ctx context.Context, cfg *config.Config, root *workspace.Root, known []string, starter workspacesocket.Starter, client string, opts *devcontainer.Options) (*workspacesocket.Sockets, error) {
	c := cfg.WorkspaceSocket
	if c == nil {
		return nil, nil
	}
	sockets, err := workspacesocket.Open(workspacesocket.Options{
		Folder:        c.Folder,
		WorkspaceRoot: root.Path(),
		MinInterval:   c.MinIntervalValue(),
		Client:        client,
		Commits:       starter,
		Context:       ctx,
	})
	if err != nil {
		return nil, err
	}
	opts.WorkspaceSocket = func(folder string) (string, error) {
		name := filepath.Base(folder)
		if own, err := root.FolderPath(name); err != nil || own != folder {
			return "", errors.New("workspace socket: the workspace's folder is not a folder of the workspace root")
		}
		return sockets.Ensure(name)
	}
	opts.RemoveWorkspaceSocket = func(folder string) error {
		name := filepath.Base(folder)
		if own, err := root.FolderPath(name); err != nil || own != folder {
			return errors.New("workspace socket: the workspace's folder is not a folder of the workspace root")
		}
		return sockets.Remove(name)
	}
	names, err := root.Names()
	if err != nil {
		sockets.Close()
		return nil, err
	}
	names = slices.Concat(names, known)
	slices.Sort(names)
	for _, name := range slices.Compact(names) {
		if _, err := sockets.Ensure(name); err != nil {
			log.Printf("menagerie: %v", err)
		}
	}
	log.Print("menagerie: workspace sockets are open")
	return sockets, nil
}

// clientPath is the workspace-commit client beside this executable, as
// the image installs it.
func clientPath() (string, error) {
	self, err := os.Executable()
	if err != nil {
		return "", errors.New("workspace socket client: the menagerie executable's path is unknown")
	}
	return filepath.Join(filepath.Dir(self), workspacesocket.ClientName), nil
}

// containers are the parts that run template hooks and initializeCommand
// in throwaway containers.
type containers struct {
	docker *throwaway.Docker
	images *throwaway.Images
	hooks  *throwaway.HookRunner
}

// throwawayContainers composes the throwaway containers on docker, as the
// services' user, with the configured runner images, removes the ones a
// previous run left, and gives the devcontainer runtime options their
// initializeCommand runner.
func throwawayContainers(ctx context.Context, cfg *config.Config, root *workspace.Root, docker *dockerclient.Client, opts *devcontainer.Options) containers {
	images := runnerImages(cfg, docker)
	runner := throwaway.NewDocker(docker, throwaway.DockerOptions{
		Root:        root.Path(),
		User:        throwaway.ServiceUser(),
		Credentials: pullCredentials(opts.Credentials),
	})
	if n, err := runner.RemoveLeftovers(ctx); err != nil {
		log.Printf("menagerie: removing leftover throwaway containers: %v", err)
	} else if n > 0 {
		log.Printf("menagerie: removed %d leftover throwaway containers", n)
	}
	opts.Containers, opts.BindSources, opts.RunnerImage = runner, runner, images.ForWorkspace
	return containers{docker: runner, images: images, hooks: throwaway.NewHookRunner(runner, cfg.TemplateService.CandidateFolder)}
}

// serveHooks serves the template service's routes on the hook runner
// socket at path until stop, which also removes the socket: hooks, and
// GitHub App credentials from apps, which may be none. errs receives a
// serving failure.
func serveHooks(ctx context.Context, path string, hooks *throwaway.HookRunner, apps githubapp.Apps) (errs <-chan error, stop func(), err error) {
	listener, err := throwaway.ListenHookRunner(path)
	if err != nil {
		return nil, nil, fmt.Errorf("hook runner socket: %w", err)
	}
	server := &http.Server{Handler: hookRoutes(hooks, apps), BaseContext: func(net.Listener) context.Context { return ctx }}
	failed := make(chan error, 1)
	go func() {
		if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
			failed <- fmt.Errorf("hook runner socket: %w", err)
		}
	}()
	return failed, func() {
		_ = server.Close()
		_ = os.Remove(path)
	}, nil
}

// hookRoutes are the hook runner socket's routes: the credential route,
// and every other path to hooks, which answers the paths it does not
// serve.
func hookRoutes(hooks *throwaway.HookRunner, apps githubapp.Apps) http.Handler {
	credentials := githubapp.Handler(apps)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == githubapp.CredentialPath {
			credentials.ServeHTTP(w, r)
			return
		}
		hooks.ServeHTTP(w, r)
	})
}

// hostRequests are what the agent of this host answers a request with that is no
// job.
func hostRequests(cfg *config.Config, root *workspace.Root, runtime *devcontainer.Runtime, clients provisioning.Clients, credentials *gitcreds.Source) agent.HostRequests {
	policySource, _ := clients.Bindings.(agent.PolicySource)
	return agent.HostRequests{
		Root: root, Status: runtime,
		// Runs in the workspace's own container, as the t3code-server
		// Feature's service user.
		PairingTokens: t3code.NewMinter(runtime.Docker()),
		Policies:      policySource, Credentials: credentials,
		Templates: templatecheck.Checks{Templates: templates.New(cfg.TemplateService.Socket), Credentials: credentials},
		Backups:   &backups.Repositories{Credentials: credentials},
	}
}

// signedIn serves server behind manager sign-in: the sign-in routes are
// added to it, and every other route requires a manager session.
func signedIn(server *api.Server, c config.OIDC) (http.Handler, error) {
	authn, err := auth.New(auth.Config{Issuer: c.Issuer, ClientID: c.ClientID, RedirectURL: c.RedirectURL, Scopes: c.Scopes})
	if err != nil {
		return nil, fmt.Errorf("oidc: %w", err)
	}
	authn.Register(server)
	return authn.Wrap(server), nil
}

// newCommits composes the commit operation. A commit that the agent starts itself is
// backed up by the assignment in held, so it needs no controller. None is made while the
// workspace root cannot be used.
func newCommits(root *workspace.Root, held *agentstore.Store, repositories *backups.Repositories, manager *jobs.Manager) *commits.Commits {
	assigned := func(ctx context.Context, workspace string) (agentprotocol.Assignment, error) {
		if _, err := held.See(ctx, root); err != nil {
			return agentprotocol.Assignment{}, err
		}
		if err := held.Moving(ctx, workspace); err != nil {
			return agentprotocol.Assignment{}, err
		}
		return held.BackedUp(ctx, workspace)
	}
	return commits.New(commits.Options{Root: root, Assigned: assigned, Jobs: manager,
		Remote: func(a agentprotocol.Assignment) commits.Remote { return repositories.For(a) }})
}

// hostOperations are what the agent of this host does for a start-job, and the
// interviews of its creates and upgrades. Backups reach their repository with
// the credential it names, from credentials. Template hooks run through hooks in
// the template's runner image; nil hooks refuse every hook. Every job that can
// create a container runs through steps, which keep what they provision in held. What
// the controller has to record goes through records.
func hostOperations(cfg *config.Config, root *workspace.Root, held *agentstore.Store, records *agent.Records, credentials *gitcreds.Source, steps *provisioning.Steps, commitJobs *commits.Commits, hooks *throwaway.HookRunner, images *throwaway.Images) (agent.Operations, agent.Interviews) {
	options := workflows.Options{
		Root: root,
		Holds: func(ctx context.Context, workspace string) (bool, error) {
			h, err := held.Held(ctx, workspace)
			return !h.Empty(), err
		},
		Record:    records.BackupRepository,
		Templates: templates.New(cfg.TemplateService.Socket),
		Remotes:   &backups.Repositories{Credentials: credentials},
		Runtime:   func(a agentprotocol.Assignment) workflows.Runtime { return steps.For(a) },
		Hooks:     hooks,
	}
	if images != nil {
		options.RunnerImage = images.ForTemplate
	}
	if cfg.JobLimits != nil {
		options.RestartLimit = cfg.JobLimits.Operations.Start.Value()
	}
	flows := workflows.New(options)
	operations := agent.ContainerOperations(root, func(a agentprotocol.Assignment) agent.ContainerRuntime { return steps.For(a) })
	for name, operation := range flows.Operations() {
		operations[name] = operation
	}
	operations[agentprotocol.OperationCommit] = commitJobs.Operation()
	operations[agentprotocol.OperationApplyPolicies] = func(_ context.Context, command agentprotocol.StartJob) (jobs.Runner, error) {
		folder, err := agent.ExistingFolder(root, command.Assignment.Workspace)
		if err != nil {
			return nil, err
		}
		return func(ctx context.Context, run *jobs.Run) error {
			return steps.For(command.Assignment).ApplyPolicies(ctx, folder, run)
		}, nil
	}
	return operations, flows
}

// newServer composes the workspace API, whose jobs and host requests go to hosts,
// and the web UI embedded at build time. It gets nothing of the configuration: that is of this
// process, and what the API says of a host is for the host to say.
func newServer(data *store.Store, hosts *controller.Controller, versions *registry.Registry) *api.Server {
	return api.New(api.Options{
		Data:     data,
		Hosts:    hosts,
		Registry: versions,
		Backups:  &backuprepos.Registry{Data: data, HostCheck: hosts.CheckBackupRepository},
		Version:  version(),
		UI:       web.FS,
	})
}

// gitCredentials are the credentials a backup repository can name: the
// configured apps, and the keys the SSH agent socket in the Wyrwood
// consumer directory offers, without provisioning's operator key. A
// registration that names none keeps the earlier rule: over https on an
// App's server, a contents write token of the first App that serves it;
// over SSH, every key the agent offers.
func gitCredentials(cfg *config.Config, apps githubapp.Apps) *gitcreds.Source {
	source := &gitcreds.Source{Apps: apps, Socket: filepath.Join(cfg.WyrwoodDirectory, backup.AgentSocketName)}
	if p := cfg.Provisioning; p != nil && p.Wyrwood != nil {
		source.Excluded = p.Wyrwood.OperatorKey
	}
	return source
}

// gitHubApps are the configured GitHub Apps' token minters, in
// configuration order, each signing through its Transit key at the Wyrwood
// vault socket; none when no App is configured.
func gitHubApps(cfg *config.Config) (githubapp.Apps, error) {
	var apps githubapp.Apps
	for _, g := range cfg.Apps() {
		signer, err := githubapp.NewTransit(registrycreds.SocketAddress(cfg.WyrwoodDirectory), g.TransitKey)
		if err != nil {
			return nil, err
		}
		m, err := githubapp.New(githubapp.Options{AppID: g.AppID, Signer: signer, Installations: g.Installations, Server: g.Server})
		if err != nil {
			return nil, err
		}
		apps = append(apps, githubapp.App{Name: g.Name, Server: g.Server, Minter: m})
	}
	return apps, nil
}

// provisioningClients are the host's provisioning services, as configuration
// names them. A section it lacks gives no client, and a declaration that needs
// it fails its job.
func provisioningClients(cfg *config.Config) (provisioning.Clients, error) {
	var clients provisioning.Clients
	p := cfg.Provisioning
	if p == nil {
		return clients, nil
	}
	clients.Wait = p.ReadinessWait.Value()
	if w := p.Wyrwood; w != nil {
		client, err := wyrwood.New(wyrwood.Config{
			Controller:  w.Controller,
			HostKey:     w.HostKey,
			Agent:       w.Agent,
			OperatorKey: w.OperatorKey,
			Socket:      filepath.Join(cfg.WyrwoodDirectory, backup.AgentSocketName),
		})
		if err != nil {
			return clients, err
		}
		clients.Bindings, clients.Agent = client, w.Agent
	}
	if x := p.Xolotl; x != nil {
		clients.KeyPolicy = x.KeyPolicy
		if x.KeyPolicy == "" {
			log.Print("menagerie: provisioning.xolotl.key-policy is absent; a workspace needing a new Xolotl key fails as provisioning-unavailable")
		}
		secrets, err := openbaokv.New(registrycreds.SocketAddress(cfg.WyrwoodDirectory), x.KeySecret.KVMount)
		if err != nil {
			return clients, err
		}
		client, err := xolotl.New(x.URL, secrets, x.KeySecret.Path)
		if err != nil {
			return clients, err
		}
		clients.Keys = client
	}
	return clients, nil
}

// jobLimits are the configured time limits of a host's jobs.
func jobLimits(cfg *config.Config) jobs.Limits {
	l := cfg.JobLimits
	if l == nil {
		return jobs.Limits{}
	}
	limits := jobs.Limits{Default: l.Default.Value(), Operations: map[string]time.Duration{}, Phases: map[string]time.Duration{}}
	for name, d := range l.Operations.ByName() {
		if d != "" {
			limits.Operations[name] = d.Value()
		}
	}
	// Each step of a move is a job here. Only the copy has the move's limit, and none by default,
	// because how long it takes depends on the workspace's size. The others build and start.
	limits.Operations[agentprotocol.OperationMoveCopy] = l.Operations.ByName()["move"].Value()
	if start := l.Operations.Start; start != "" {
		limits.Operations[agentprotocol.OperationMoveBuild], limits.Operations[agentprotocol.OperationMoveStart] = start.Value(), start.Value()
	}
	for name, d := range l.Phases {
		limits.Phases[name] = d.Value()
	}
	return limits
}

// alertWebhook is the configured alert webhook, or nil. Console links in alerts
// start with the browser origin of the OIDC redirect URL.
func alertWebhook(cfg *config.Config) (*alerts.Webhook, error) {
	if cfg.Alerts == nil {
		return nil, nil
	}
	redirect, err := url.Parse(cfg.OIDC.RedirectURL)
	if err != nil {
		return nil, fmt.Errorf("oidc.redirect-url: %w", err)
	}
	return alerts.New(alerts.Options{URL: string(cfg.Alerts.Webhook), Origin: redirect.Scheme + "://" + redirect.Host})
}

// runnerImages chooses the throwaway containers' images: a template's own runner
// image, else the configured one, else Menagerie's own image.
func runnerImages(cfg *config.Config, docker throwaway.Inspector) *throwaway.Images {
	return &throwaway.Images{Default: cfg.RunnerImage, Docker: docker}
}

// pullCredentials gives runner image pulls the credential source of the
// devcontainer operations.
func pullCredentials(source func(context.Context) devcontainer.RegistryAuth) func(context.Context) throwaway.RegistryAuth {
	if source == nil {
		return nil
	}
	return func(ctx context.Context) throwaway.RegistryAuth {
		if auth := source(ctx); auth != nil {
			return auth
		}
		return nil
	}
}

// runtimeOptions configures the devcontainer runtime: registry
// credentials, and the local-env allowlist over Menagerie's environment.
func runtimeOptions(cfg *config.Config) (devcontainer.Options, error) {
	credentials, err := registryCredentials(cfg)
	if err != nil {
		return devcontainer.Options{}, err
	}
	return devcontainer.Options{Credentials: credentials, LocalEnv: cfg.LocalEnv, Own: throwaway.MountedContainerIDs("/proc/self/mountinfo")}, nil
}

// registryCredentials returns the per-operation registry credential source:
// OpenBao read through the Wyrwood vault socket for the configured
// registries, anonymous for every other registry.
func registryCredentials(cfg *config.Config) (func(context.Context) devcontainer.RegistryAuth, error) {
	rc := cfg.RegistryCredentials
	if rc == nil {
		return nil, nil
	}
	source, err := registrycreds.NewOpenBao(registrycreds.SocketAddress(cfg.WyrwoodDirectory), rc.KVMount)
	if err != nil {
		return nil, err
	}
	entries := make([]registrycreds.Entry, 0, len(rc.Registries))
	for _, r := range rc.Registries {
		entries = append(entries, registrycreds.Entry{Registry: r.Registry, Path: r.Path})
	}
	registries, err := registrycreds.New(source, entries)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context) devcontainer.RegistryAuth { return registries.Operation(ctx) }, nil
}
