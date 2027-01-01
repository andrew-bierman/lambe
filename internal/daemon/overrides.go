package daemon

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/enqueue"
	"github.com/andrew-bierman/lambe/internal/gate"
	"github.com/andrew-bierman/lambe/internal/overrides"
	"github.com/andrew-bierman/lambe/internal/symphony"
)

// LoadOverrides opens the override sources of one store: the user's
// overrides.yaml, .lambe.local.yaml in the store's directory, and the flags
// `lambe run` was given.
func LoadOverrides(cfg *config.Config) (*overrides.Set, error) {
	opts := overrides.Options{UserPath: overrides.UserPath(), Flags: cfg.Overrides}
	if len(cfg.Trackers) > 0 {
		opts.RepoDir = cfg.Trackers[0].Path
	}
	return overrides.Load(opts)
}

// RunPlan is what a run on one route would use under the current layers.
type RunPlan struct {
	// Role is the named workflow, or empty.
	Role     string
	Settings overrides.Settings
	// Sources names the layer that supplied each setting.
	Sources map[string]string
	// Gates is the completion-gate snapshot; nil leaves the choice to the
	// gate runner's own directory.
	Gates []gate.Spec
	// Stages is the workflow's stage graph with every stage's gates resolved.
	Stages []symphony.Stage
}

// Harnesses lists the harnesses the plan's runs can use: the failover chain,
// then those named by stages.
func (p RunPlan) Harnesses() []symphony.HarnessChoice {
	choices := p.Settings.Chain()
	for _, stage := range p.Stages {
		if stage.Harness.Name != "" && !slices.Contains(choices, stage.Harness) {
			choices = append(choices, stage.Harness)
		}
	}
	return choices
}

// PlanRuns resolves every route of a store from the files on disk. An
// unreadable workflow contributes nothing: its own check reports it.
func PlanRuns(cfg *config.Config, layers overrides.Layers) ([]RunPlan, error) {
	routes := cfg.Workflows
	if len(routes) == 0 {
		routes = []config.NamedWorkflow{{Path: cfg.WorkflowPath}}
	}
	plans := make([]RunPlan, 0, len(routes))
	for _, route := range routes {
		wf := &symphony.Workflow{}
		if content, err := symphony.ReadWorkflow(route.Path); err == nil {
			if parsed, err := symphony.ParseWorkflow(content, symphony.OSEnv); err == nil {
				wf = parsed
			}
		}
		plan, err := planRun(cfg, layers, route, wf)
		if err != nil {
			return nil, err
		}
		plans = append(plans, plan)
	}
	return plans, nil
}

// PlanWorkflow resolves the named workflow for a task about to be queued on it.
// An unknown name has an empty plan. A plan that cannot be resolved is an
// [enqueue.ErrInvalid].
func PlanWorkflow(cfg *config.Config, layers overrides.Layers, name string) (RunPlan, error) {
	i := slices.IndexFunc(cfg.Workflows, func(route config.NamedWorkflow) bool { return route.Name == name })
	if i < 0 {
		return RunPlan{}, nil
	}
	one := *cfg
	one.Workflows = cfg.Workflows[i : i+1]
	plans, err := PlanRuns(&one, layers)
	if err != nil {
		return RunPlan{}, fmt.Errorf("%w: %w", enqueue.ErrInvalid, err)
	}
	return plans[0], nil
}

// planRun merges the layers for one route over its workflow and checks the
// result as a whole.
func planRun(cfg *config.Config, layers overrides.Layers, route config.NamedWorkflow, wf *symphony.Workflow) (RunPlan, error) {
	plan := RunPlan{Role: route.Name}
	fail := func(err error) (RunPlan, error) {
		if route.Name != "" {
			err = fmt.Errorf("workflow %s: %w", route.Name, err)
		}
		return plan, err
	}
	front, err := overrides.FromWorkflow(wf, filepath.Dir(route.Path))
	if err != nil {
		return fail(fmt.Errorf("%s: %w", route.Path, err))
	}
	harnessName := cmp.Or(route.Harness, cfg.Harness, "pi")
	target := overrides.Target{Role: route.Name}
	if len(cfg.Trackers) > 0 {
		target.Store, target.Dir = cfg.Trackers[0].Name, cfg.Trackers[0].Path
	}
	plan.Settings, plan.Sources = overrides.Merge(layers.Stack(target,
		overrides.Layer{Name: "config", Settings: &overrides.Settings{Harness: &harnessName}},
		overrides.Layer{Name: "WORKFLOW.md", Settings: front}))

	for _, choice := range plan.Settings.Chain() {
		if err := checkChoice(cfg, choice); err != nil {
			return fail(err)
		}
	}
	silence := value(plan.Settings.SilenceTimeout, cfg.Supervisor.SilenceTimeout)
	turn := value(plan.Settings.TurnTimeout, cfg.Supervisor.TurnTimeout)
	if (plan.Settings.SilenceTimeout != nil || plan.Settings.TurnTimeout != nil) && turn <= silence {
		return fail(fmt.Errorf("supervisor.turn_timeout (%s) must exceed silence_timeout (%s)", turn, silence))
	}
	if plan.Stages, err = planStages(cfg, filepath.Dir(route.Path), wf); err != nil {
		return fail(fmt.Errorf("%s: %w", route.Path, err))
	}
	if plan.Gates, err = planGates(cfg, route, plan.Settings); err != nil {
		return fail(fmt.Errorf("%w: %w", errGates, err))
	}
	return plan, nil
}

// planStages checks every stage's harness and snapshots its gates. A setting
// that is wrong in any stage is reported before a gate directory that cannot
// be loaded, which is an errGates.
func planStages(cfg *config.Config, dir string, wf *symphony.Workflow) ([]symphony.Stage, error) {
	stages := slices.Clone(wf.Stages) // the loaded workflow is shared
	var unloaded error
	for i := range stages {
		stage := &stages[i]
		fail := func(err error) error { return fmt.Errorf("stage %q: %w", stage.ID, err) }
		if stage.Harness.Name != "" {
			if err := checkChoice(cfg, stage.Harness); err != nil {
				return nil, fail(err)
			}
		}
		settings, err := overrides.FromStage(*stage, dir)
		if err != nil {
			return nil, fail(err)
		}
		specs := settings.GateChecks
		if settings.GateDir != nil {
			specs, err = gate.LoadDir(*settings.GateDir)
			if err == nil && len(specs) == 0 {
				err = fmt.Errorf("%w in %s", ErrNoGates, *settings.GateDir)
			}
			if err != nil {
				unloaded = cmp.Or(unloaded, fail(fmt.Errorf("%w: %w", errGates, err)))
				continue
			}
		}
		if specs == nil {
			continue
		}
		if stage.GateSpec, err = json.Marshal(specs); err != nil {
			return nil, fail(err)
		}
		stage.GateCheckTimeout = value(settings.GateCheckTimeout, 0)
	}
	return stages, unloaded
}

// CheckStages reports a stage of the workflow at path whose harness or gates
// cannot be used. ParseWorkflow has already validated the graph itself.
func CheckStages(cfg *config.Config, path string, wf *symphony.Workflow) error {
	_, err := planStages(cfg, filepath.Dir(path), wf)
	return err
}

// errGates marks a plan whose settings are valid but whose gates cannot load.
var errGates = errors.New("completion gates unavailable")

// ErrNoGates marks a gate source that defines no completion gates at all. It
// is the only gate error whose fix is to add one.
var ErrNoGates = errors.New("no completion gates")

// planGates loads the completion gates a run is judged by.
func planGates(cfg *config.Config, route config.NamedWorkflow, s overrides.Settings) ([]gate.Spec, error) {
	dir := route.GateDir
	switch {
	case s.GateChecks != nil:
		return s.GateChecks, nil
	case s.GateDir != nil:
		dir = *s.GateDir
	case route.Name == "":
		return nil, nil
	case dir == "" && len(cfg.Trackers) > 0:
		dir = cfg.Trackers[0].FormulasDir()
	}
	specs, err := gate.LoadDir(dir)
	if err != nil {
		return nil, err
	}
	if len(specs) == 0 {
		return nil, fmt.Errorf("%w in %s", ErrNoGates, dir)
	}
	return specs, nil
}

// checkChoice rejects a harness the configuration does not define and a model
// the harness has no way to receive.
func checkChoice(cfg *config.Config, choice symphony.HarnessChoice) error {
	if !cfg.HasHarness(choice.Name) {
		return fmt.Errorf("unknown harness %q; choose %s, or a configured profile", choice.Name, strings.Join(config.BuiltinHarnessNames(), ", "))
	}
	driver := cfg.Profile(choice.Name).Driver
	if choice.Model != "" && !config.PresetSupportsModel(driver) {
		return fmt.Errorf("harness %q cannot take a model setting (driver %s); choose the model in its harness profile command", choice.Name, driver)
	}
	return nil
}

// modelArgs returns the command-line flags that select a model. The app-server
// takes it in the thread request instead.
func modelArgs(driver, model string) []string {
	if model == "" || driver == "codex-app-server" {
		return nil
	}
	return []string{"--model", model}
}

func value[T any](override *T, inherited T) T {
	if override != nil {
		return *override
	}
	return inherited
}

// pinnedChain is the harness chain to pin, or nil when nothing overrides the
// configured harness: such a run follows the config file across restarts.
func (p RunPlan) pinnedChain() []symphony.HarnessChoice {
	chain := p.Settings.Chain()
	if len(chain) == 1 && chain[0].Model == "" && p.Sources["harness"] == "config" {
		return nil
	}
	return chain
}

// apply pins the plan onto a claimed workflow revision.
func (p RunPlan) apply(wf *symphony.Workflow) error {
	s := p.Settings
	wf.Name = p.Role
	wf.MaxTurns = value(s.MaxTurns, wf.MaxTurns)
	wf.HookTimeout = value(s.HookTimeout, wf.HookTimeout)
	if len(s.Hooks) > 0 {
		// The loaded workflow is shared; never write to its map.
		hooks := map[symphony.HookName]string{}
		maps.Copy(hooks, wf.Hooks)
		maps.Copy(hooks, s.Hooks)
		wf.Hooks = hooks
	}
	run := &symphony.RunSettings{
		Harnesses:        p.pinnedChain(),
		SilenceTimeout:   value(s.SilenceTimeout, 0),
		TurnTimeout:      value(s.TurnTimeout, 0),
		ProbeWindow:      value(s.ProbeWindow, 0),
		MaxRetryBackoff:  value(s.MaxRetryBackoff, 0),
		AttemptCap:       value(s.AttemptCap, 0),
		GateCheckTimeout: value(s.GateCheckTimeout, 0),
	}
	for _, key := range slices.Sorted(maps.Keys(s.Env)) {
		run.Env = append(run.Env, key+"="+s.Env[key])
	}
	wf.Run = run
	wf.Stages = p.Stages
	if p.Gates != nil {
		specs, err := json.Marshal(p.Gates)
		if err != nil {
			return err
		}
		wf.GateSpec = specs
	}
	return nil
}

// CheckRuns fails startup before claiming work when a route's primary harness,
// or one a stage names, cannot be launched. An unavailable fallback only gets a warning, because
// failover passes over it.
func CheckRuns(cfg *config.Config, plans []RunPlan, warn func(harness string, err error)) error {
	checked := map[string]bool{}
	for _, plan := range plans {
		for i, choice := range plan.Settings.Chain() {
			if checked[choice.Name] {
				continue
			}
			err := checkOneHarness(cfg, choice.Name)
			switch {
			case err == nil:
				checked[choice.Name] = true
			case i == 0:
				return err
			case warn != nil:
				checked[choice.Name] = false
				warn(choice.String(), err)
			}
		}
		for _, stage := range plan.Stages {
			if stage.Harness.Name == "" || checked[stage.Harness.Name] {
				continue
			}
			if err := checkOneHarness(cfg, stage.Harness.Name); err != nil {
				return fmt.Errorf("stage %q: %w", stage.ID, err)
			}
			checked[stage.Harness.Name] = true
		}
	}
	return nil
}

// HarnessAvailable implements symphony.HarnessChecker.
func (r *harnessRunner) HarnessAvailable(choice symphony.HarnessChoice) error {
	if r.factory != nil || r.cfg == nil {
		return nil
	}
	return checkOneHarness(r.cfg, choice.Name)
}

// checkOneHarness reports why this machine cannot launch the named harness.
// With worker.local: false agents only run on worker hosts, so the harness
// need only be known here.
func checkOneHarness(cfg *config.Config, name string) error {
	one := *cfg
	one.Harness = name
	if !cfg.Worker.Local && len(cfg.WorkerHosts()) > 0 {
		_, err := HarnessCommand(&one)
		return err
	}
	argv, err := launchCommand(&one)
	if err != nil {
		return err
	}
	if len(one.Profile(name).Command) > 0 {
		return nil
	}
	return checkAdapterRuntime(argv)
}

// wireOverrides makes every claim resolve its settings through the override
// layers, and rejects an edit to any layer that would leave a route without
// valid settings.
func (b *loopBuilder) wireOverrides(routes []config.NamedWorkflow) error {
	d, l := b.d, b.loop
	set := d.opts.Overrides
	set.SetLog(d.log)
	// The harness runner is built from the initial configuration, so routes
	// and harness profiles are resolved against the same one.
	cfg := d.opts.Config
	type route struct {
		config.NamedWorkflow
		loader *symphony.Loader
	}
	byLabel := map[string]route{"": {config.NamedWorkflow{Path: d.opts.WorkflowPath}, b.loader}}
	if len(routes) > 0 {
		byLabel = make(map[string]route, len(routes))
		for _, named := range routes {
			byLabel[named.Label] = route{named, l.WorkflowRoutes[named.Label]}
		}
	}
	// Routes can share one workflow file, and an edit must suit all of them.
	shared := map[*symphony.Loader][]config.NamedWorkflow{}
	// Check routes in a fixed order, so that an edit several of them refuse
	// gives the same error on every retry and is reported once.
	labels := slices.Sorted(maps.Keys(byLabel))
	for _, label := range labels {
		r := byLabel[label]
		shared[r.loader] = append(shared[r.loader], r.NamedWorkflow)
	}
	for loader, named := range shared {
		err := loader.SetValidator(func(wf *symphony.Workflow) error {
			for _, one := range named {
				// Gate files are not part of the workflow: a missing one
				// blocks the claim, not the workflow edit.
				if _, err := planRun(cfg, set.Layers(), one, wf); err != nil && !errors.Is(err, errGates) {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("resolve run settings: %w", err)
		}
	}
	err := set.SetValidator(func(layers overrides.Layers) error {
		for _, label := range labels {
			r := byLabel[label]
			plan, err := planRun(cfg, layers, r.NamedWorkflow, r.loader.Current())
			if errors.Is(err, errGates) && plan.Settings.GateDir == nil {
				continue // the configured gates, not the edit, are at fault
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("resolve run settings: %w", err)
	}
	l.PrepareWorkflow = func(label string, wf symphony.Workflow) (symphony.Workflow, error) {
		r, ok := byLabel[label]
		if !ok {
			return wf, fmt.Errorf("no workflow for label %q", label)
		}
		plan, err := planRun(cfg, set.Layers(), r.NamedWorkflow, &wf)
		if err != nil {
			return wf, err
		}
		if plan.Gates == nil && len(cfg.Trackers) > 0 {
			// The gate runner keeps the first gates it loads for a workflow
			// revision, so without a snapshot a formula edit would not reach
			// new runs until the workflow changes too.
			if plan.Gates, err = gate.LoadDir(cfg.Trackers[0].FormulasDir()); err != nil {
				return wf, fmt.Errorf("%w: %w", errGates, err)
			}
		}
		if primary := plan.Settings.Chain()[0]; plan.Sources["harness"] != "config" {
			// Startup checked the harness of that day; an edit can name one
			// that is not installed. Leave the task unclaimed until it is.
			if checker, ok := d.asm.Runner.(symphony.HarnessChecker); ok {
				if err := checker.HarnessAvailable(primary); err != nil {
					return wf, err
				}
			}
		}
		if checker, ok := d.asm.Runner.(symphony.HarnessChecker); ok {
			for _, stage := range plan.Stages {
				if stage.Harness.Name == "" {
					continue
				}
				if err := checker.HarnessAvailable(stage.Harness); err != nil {
					return wf, fmt.Errorf("stage %q: %w", stage.ID, err)
				}
			}
		}
		if err := plan.apply(&wf); err != nil {
			return wf, err
		}
		if len(plan.Sources) > 1 || plan.Sources["harness"] != "config" {
			d.log.Info("run settings resolved", "workflow", r.Name, "harnesses", fmt.Sprint(plan.Settings.Chain()), "sources", plan.Sources)
		}
		return wf, nil
	}
	return nil
}
