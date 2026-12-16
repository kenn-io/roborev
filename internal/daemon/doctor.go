package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"
	"uuid"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/kata"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/tokens"
)

// doctorKataHealthTimeout bounds the optional `kata health --json` subprocess
// inside humaDoctorAgents so an unreachable remote Kata daemon cannot stall
// the rest of the doctor response (liveDoctorDaemon.Agents sets no total HTTP
// timeout). 10s matches ResolveDoctorUsageProvider's ProbeAgentsView budget
// in the same handler.
const doctorKataHealthTimeout = 10 * time.Second

// hookTools maps a [[hooks]] type to the CLI the daemon runs for it.
var hookTools = map[string]string{
	"kata":  "kata",
	"beads": "bd",
}

// humaDoctorAgents reports which agents and hook tools the daemon process can
// run, and probes its usage provider. The CLI compares this with its own view to find
// commands that are on the user's PATH but not on the daemon's.
func (s *Server) humaDoctorAgents(
	ctx context.Context, input *DoctorAgentsInput,
) (*DoctorAgentsOutput, error) {
	repo := strings.TrimSpace(input.Repo)
	cfg := s.configWatcher.Config()
	resp := &DoctorAgentsOutput{}
	usage := ResolveDoctorUsageProvider(ctx, cfg)
	resp.Body.UsageProvider = &usage
	var repoCfg *config.RepoConfig
	var rawRepo map[string]any
	if repo != "" {
		cfg = cfg.ForRepo(repo)
		loaded, raw, err := config.LoadRepoConfigWithRaw(repo)
		if err != nil {
			resp.Body.RepoConfigError = err.Error()
		} else {
			repoCfg, rawRepo = loaded, raw
		}
	}
	resp.Body.PathEnv = os.Getenv("PATH")
	resp.Body.Agents = agent.DiagnoseAll(repoCfg, cfg)
	for _, name := range input.Agent {
		if name = strings.TrimSpace(name); name != "" {
			resp.Body.Requested = append(resp.Body.Requested, agent.Diagnose(repoCfg, name, cfg))
		}
	}

	hooks := append([]config.HookConfig{}, cfg.Hooks...)
	if repoCfg != nil {
		hooks = append(hooks, repoCfg.Hooks...)
	}
	resp.Body.KataConnection = s.doctorKataConnection(ctx, repo, hooks)
	mode := config.ResolveKataRubricsMode(repoCfg, cfg)
	seen := map[string]bool{}
	addTool := func(tool string, apiHook bool) {
		if seen[tool] {
			return
		}
		if apiHook && tool == "kata" && cfg.Integrations.Kata.Enabled {
			// The daemon files through the Kata API, so the kata CLI is not needed.
			return
		}
		seen[tool] = true
		d := agent.Diagnosis{Name: tool, Command: tool}
		if path, err := exec.LookPath(tool); err != nil {
			d.Error = err.Error()
		} else {
			d.Available = true
			d.Path = path
		}
		resp.Body.HookTools = append(resp.Body.HookTools, d)
	}
	for _, h := range hooks {
		if tool, ok := hookTools[h.Type]; ok {
			addTool(tool, true)
		}
	}
	if repo != "" {
		result := &DoctorRubricSetup{Mode: mode, State: "off"}
		resp.Body.RubricSetup = result
		if result.Mode == "current" {
			c := kata.NewCLIClient(repo)
			binding, err := c.Binding(ctx)
			switch {
			case errors.Is(err, kata.ErrNoBinding):
				result.State = "binding_missing"
			case err != nil:
				result.State, result.Error = "binding_error", err.Error()
			default:
				result.Project = binding.Project
				addTool("kata", false)
				result.State = "kata_missing"
				for _, d := range resp.Body.HookTools {
					if d.Name == "kata" && d.Available {
						result.State = "unknown"
						probeCtx, cancel := context.WithTimeout(ctx, doctorKataHealthTimeout)
						readHealth := c.DocbankHealth
						if s.doctorKataHealth != nil {
							readHealth = func(probeCtx context.Context) (kata.DocbankHealth, error) {
								return s.doctorKataHealth(probeCtx, repo)
							}
						}
						health, err := readHealth(probeCtx)
						cancel()
						switch {
						case err == nil && (health.Credential == "ok" || health.Credential == "missing"):
							result.State = health.Credential
						case errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil:
							result.Error = fmt.Sprintf("Kata health timed out after %s", doctorKataHealthTimeout)
						case err != nil:
							// Kata stderr may contain credentials; do not return it.
							result.Error = "Kata health could not be read"
						}
						break
					}
				}
			}
		}
	}
	panels, err := ResolveDoctorPanels(repo, repoCfg, rawRepo, cfg)
	if err != nil {
		resp.Body.PanelsError = err.Error()
	}
	resp.Body.Panels = panels
	return resp, nil
}

// doctorKataConnection evaluates the daemon's Kata API connection for repo
// without writing to Kata. The daemon holds the credential and runs the hooks,
// so only its answer says whether they can file. It checks every project a
// kata hook files into and reports the first one that is not usable.
func (s *Server) doctorKataConnection(ctx context.Context, repo string, hooks []config.HookConfig) *DoctorKataConnection {
	cfg := s.configWatcher.Config().Integrations.Kata
	probeCtx, cancel := context.WithTimeout(ctx, doctorKataHealthTimeout)
	defer cancel()
	report := func(status kata.Status) *DoctorKataConnection {
		return &DoctorKataConnection{
			Enabled: cfg.Enabled, DefaultProject: cfg.DefaultProject,
			State: string(status.State), Project: status.Project,
			ServerVersion: status.ServerVersion, APISchemaVersion: status.APISchemaVersion,
			Message: status.Message, SecurityNote: status.SecurityNote,
		}
	}
	client, err := kata.NewAPIClient(repo, cfg)
	if err != nil {
		// Disabled, or enabled but unusable as configured.
		return report(kata.EvaluateWith(probeCtx, repo, cfg, ""))
	}
	// A kata hook names its project, or leaves it to the repository's binding
	// and then default_project.
	var named []string
	unnamed := false
	for _, h := range hooks {
		if h.Type != "kata" {
			continue
		}
		if project := strings.TrimSpace(h.Project); project == "" {
			unnamed = true
		} else if !slices.Contains(named, project) {
			named = append(named, project)
		}
	}
	status := client.EvaluateProject(probeCtx, "")
	if status.State == kata.StateProjectNotFound && !unnamed && strings.TrimSpace(cfg.DefaultProject) == "" {
		// Nothing files into or reads from an unbound repository unless a
		// hook relies on its binding, so having no project is not a fault.
		if _, err := client.Binding(probeCtx); errors.Is(err, kata.ErrNoBinding) {
			status.State, status.Message = kata.StateReady, "The Kata connection is ready."
		}
	}
	if status.State != kata.StateReady {
		return report(status)
	}
	for _, project := range named {
		if hookStatus := client.EvaluateProject(probeCtx, project); hookStatus.State != kata.StateReady {
			return report(hookStatus)
		}
	}
	return report(status)
}

// doctorPanelSources maps each kind of review to the job source that selects
// its panel: post-commit reviews use hook_review_panel, manual reviews use
// default_panel.
var doctorPanelSources = []struct{ use, source string }{
	{"post_commit", storage.JobSourcePostCommit},
	{"manual", ""},
}

// ResolveDoctorPanels reports what queueing a post-commit or manual review
// would run, for every config a review can use: the default arm and, when a
// review experiment is enabled, its experimental arm. Panels are selected and
// planned by the same functions that queue a review, and the synthesis agent
// is resolved the way the worker resolves it. Identical outcomes are merged;
// an experimental arm is listed separately only when its outcome differs.
// Agent lookups use the calling process's PATH, so the daemon's answer is
// authoritative; the CLI calls this directly only when the daemon cannot be
// asked.
func ResolveDoctorPanels(
	repo string, repoCfg *config.RepoConfig, rawRepo map[string]any, cfg *config.Config,
) ([]DoctorPanel, error) {
	arms, err := config.WorkflowExperimentArms(config.ExperimentWorkflowReview, cfg, repoCfg, rawRepo)
	if err != nil {
		return nil, err
	}
	var panels []DoctorPanel
	for _, arm := range arms {
		for _, src := range doctorPanelSources {
			name := arm.PanelName(src.source)
			if name == "" {
				continue
			}
			p := planDoctorPanel(context.Background(), repo, name, arm.RepoConfig, cfg)
			if arm.Arm == config.ExperimentArmExperimental {
				p.Experiment = arm.ExperimentID
			}
			panels = mergeDoctorPanel(panels, p, src.use)
		}
	}
	return panels, nil
}

// planDoctorPanel plans one panel with planPanelRun and resolves its
// synthesis agent with the worker's resolution.
func planDoctorPanel(ctx context.Context, repo, name string, repoCfg *config.RepoConfig, cfg *config.Config) DoctorPanel {
	p := DoctorPanel{Name: name}
	plan, err := planPanelRun(targetDescriptor{}, name, uuid.UUID{}, repoCfg, cfg)
	if err != nil {
		p.Error = err.Error()
		return p
	}
	for _, o := range plan.memberOpts {
		probeSignInIfRelevant(ctx, repoCfg, cfg, signInProbeTarget{o.Agent, o.Model}, signInProbeTarget{o.BackupAgent, o.BackupModel})
		p.Members = append(p.Members, DoctorPanelMember{Name: o.PanelMemberName, Agent: o.Agent})
		if agent.SignInNeededForModel(o.Agent, o.Model) && !backupCanRun(repoCfg, o.BackupAgent, o.BackupModel, cfg) {
			p.Error = fmt.Sprintf("panel member %q: %s%s", o.PanelMemberName, signInNeededMarker, agent.SignInMessageForModel(o.Agent, o.Model))
			return p
		}
		if agent.SignInUnknownForModel(o.Agent, o.Model) && !backupCanRun(repoCfg, o.BackupAgent, o.BackupModel, cfg) {
			p.Error = fmt.Sprintf("panel member %q: %s%s", o.PanelMemberName, signInUnknownMarker, signInUnknownMessage(o.Agent))
			return p
		}
	}
	voting := 0
	for _, o := range plan.memberOpts {
		if !o.NonVoting {
			voting++
		}
	}
	// A lone voter passes through unless synthesis instructions ask for a
	// synthesis agent's pass over it.
	if voting <= 1 {
		instructions, err := synthesisInstructions(&storage.ReviewJob{
			JobType: storage.JobTypeSynthesis, PanelMemberConfigJSON: plan.synthOpts.PanelMemberConfigJSON,
		})
		if err == nil && instructions == "" {
			return p
		}
	}
	probeSignInIfRelevant(ctx, repoCfg, cfg, signInProbeTarget{plan.synthOpts.Agent, plan.synthOpts.Model}, signInProbeTarget{plan.synthOpts.BackupAgent, plan.synthOpts.BackupModel})
	p.Synthesis = doctorSynthesis(ctx, repo, plan.synthOpts.Agent, plan.synthOpts.Model, plan.synthOpts.BackupAgent, plan.synthOpts.BackupModel, cfg)
	return p
}

// doctorSynthesis resolves the synthesis agent the way the worker does.
func doctorSynthesis(ctx context.Context, repo, name, model, backup, backupModel string, cfg *config.Config) agent.Diagnosis {
	d := agent.Diagnosis{Name: name}
	var synthRepoCfg *config.RepoConfig
	if strings.TrimSpace(repo) != "" {
		synthRepoCfg, _, _ = config.LoadRepoConfigWithRawCtx(ctx, repo)
	}
	if a, err := agent.GetPreferredOrBackupWithConfigFromConfig(synthRepoCfg, name, cfg, backup); err != nil {
		d.Error = err.Error()
	} else {
		d.Available = true
		if agent.CanonicalName(a.Name()) != agent.CanonicalName(name) {
			model = backupModel
		}
		if agent.SignInNeededForModel(a.Name(), model) && !backupCanRun(synthRepoCfg, backup, backupModel, cfg) {
			d.Available = false
			d.Error = signInNeededMarker + agent.SignInMessageForModel(a.Name(), model)
		}
		if agent.SignInUnknownForModel(a.Name(), model) && !backupCanRun(synthRepoCfg, backup, backupModel, cfg) {
			d.Available = false
			d.Error = signInUnknownMarker + signInUnknownMessage(a.Name())
		}
		if ca, ok := a.(agent.CommandAgent); ok {
			d.Command = ca.CommandName()
		}
	}
	return d
}

// mergeDoctorPanel adds p for the given kind of review, merging it into an
// existing entry with the same outcome. The default arm is planned first, so
// an experimental arm that changes nothing merges into it.
func mergeDoctorPanel(panels []DoctorPanel, p DoctorPanel, use string) []DoctorPanel {
	for i := range panels {
		if sameDoctorPanelOutcome(panels[i], p) {
			if !slices.Contains(panels[i].UsedFor, use) {
				panels[i].UsedFor = append(panels[i].UsedFor, use)
			}
			return panels
		}
	}
	p.UsedFor = []string{use}
	return append(panels, p)
}

func sameDoctorPanelOutcome(a, b DoctorPanel) bool {
	return a.Name == b.Name && a.Error == b.Error &&
		slices.Equal(a.Members, b.Members) && a.Synthesis == b.Synthesis
}

// ResolveDoctorUsageProvider diagnoses the provider in the calling process.
// Doctor uses the daemon result when available, and labels a CLI fallback.
func ResolveDoctorUsageProvider(ctx context.Context, cfg *config.Config) DoctorUsageProvider {
	result := DoctorUsageProvider{Provider: "local_cli"}
	if cfg.AgentsView.URL != "" {
		result.Provider, result.URL = "agentsview", cfg.AgentsView.URL
	} else if cfg.Cost.Endpoint != "" {
		result.Provider = "cost_endpoint"
	}
	fetch, err := tokens.FetchConfigFromConfig(cfg)
	if err != nil {
		result.Error = err.Error()
	} else if result.Provider == "agentsview" {
		if err := fetch.ProbeAgentsView(ctx); err != nil {
			result.Error = err.Error()
		}
	}
	return result
}
