package core

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"job/internal/db"
	"job/internal/model"
	"job/internal/sequence"
)

// captureJobs collects each source job and its transitive dependencies once.
func captureJobs(store db.JobStore, jobs []*model.Job) (map[string]*model.Job, error) {
	visited := make(map[string]*model.Job)
	queue := append([]*model.Job(nil), jobs...)
	for len(queue) > 0 {
		job := queue[0]
		queue = queue[1:]
		if job == nil {
			return nil, fmt.Errorf("sequence: cannot capture a nil job")
		}
		if _, exists := visited[job.Key]; exists {
			continue
		}
		visited[job.Key] = job
		for _, dep := range job.Deps {
			if _, exists := visited[dep.Key]; exists {
				continue
			}
			upstream, err := store.Get(dep.Key)
			if err != nil {
				return nil, fmt.Errorf("sequence: fetching dependency %q: %w", dep.Key, err)
			}
			queue = append(queue, upstream)
		}
	}
	return visited, nil
}

// CaptureSequence builds a portable definition without storing it. Job aliases
// are ignored; generated IDs follow deterministic topological order.
func CaptureSequence(store db.JobStore, jobs []*model.Job) (*sequence.Definition, error) {
	graph, err := captureJobs(store, jobs)
	if err != nil {
		return nil, err
	}
	order, err := topoSort(graph)
	if err != nil {
		return nil, err
	}
	ids := make(map[string]string, len(order))
	for i, key := range order {
		ids[key] = fmt.Sprintf("step-%d", i+1)
	}
	d := &sequence.Definition{Version: sequence.FormatVersion, Automated: new(true)}
	for _, key := range order {
		job := graph[key]
		step := sequence.Step{
			ID: ids[key], Command: append([]string(nil), job.Command...), CWD: new(job.WorkDir),
		}
		for _, dep := range job.Deps {
			switch dep.Kind {
			case model.DepAfter:
				step.After = append(step.After, ids[dep.Key])
			case model.DepAfterSuccess:
				step.AfterSuccess = append(step.AfterSuccess, ids[dep.Key])
			default:
				return nil, fmt.Errorf("job %q: unknown dependency kind %q", key, dep.Kind)
			}
		}
		d.Steps = append(d.Steps, step)
	}
	if err := d.Validate(); err != nil {
		return nil, fmt.Errorf("captured sequence: %w", err)
	}
	// Preserve exact recorded directories; lift the common value only when all
	// steps share it. Mixed-directory captures keep explicit step directories.
	common := *d.Steps[0].CWD
	for _, step := range d.Steps[1:] {
		if *step.CWD != common {
			return d, nil
		}
	}
	d.CWD = new(common)
	for i := range d.Steps {
		d.Steps[i].CWD = nil
	}
	return d, nil
}

// PlanSequence validates and resolves a definition into independent execution
// descriptors. The caller supplies absolute invocation and override directories.
// No jobs are created and no working directories are accessed here.
func PlanSequence(d *sequence.Definition, invocationDir, workDirOverride string) ([]RunStep, error) {
	if err := d.Validate(); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(invocationDir) {
		return nil, fmt.Errorf("invocation directory must be absolute")
	}
	if workDirOverride != "" && !filepath.IsAbs(workDirOverride) {
		return nil, fmt.Errorf("working directory override must be absolute")
	}
	var baseDir string
	var baseDirResolved bool
	resolveBaseDir := func() (string, error) {
		if baseDirResolved {
			return baseDir, nil
		}
		baseDir = invocationDir
		if d.CWD != nil {
			expanded, err := expandCWD(*d.CWD)
			if err != nil {
				return "", fmt.Errorf("sequence cwd: %w", err)
			}
			baseDir = expanded
		}
		baseDirResolved = true
		return baseDir, nil
	}
	automated := true
	if d.Automated != nil {
		automated = *d.Automated
	}
	indices := make(map[string]int, len(d.Steps))
	for i, step := range d.Steps {
		indices[step.ID] = i
	}
	inDegree := make([]int, len(d.Steps))
	children := make([][]int, len(d.Steps))
	descriptors := make([]RunStep, len(d.Steps))
	var ready []int
	for i, step := range d.Steps {
		var workDir string
		switch {
		case workDirOverride != "":
			workDir = workDirOverride
		case step.CWD != nil:
			expanded, err := expandCWD(*step.CWD)
			if err != nil {
				return nil, fmt.Errorf("step %q: %w", step.ID, err)
			}
			workDir = expanded
		default:
			var err error
			workDir, err = resolveBaseDir()
			if err != nil {
				return nil, err
			}
		}
		run := RunStep{ID: step.ID, Command: append([]string(nil), step.Command...), WorkDir: workDir, Automated: automated}
		if step.Run != nil {
			run.Command = []string{"sh", "-c", *step.Run}
		}
		if step.Automated != nil {
			run.Automated = *step.Automated
		}
		for _, id := range step.After {
			run.Deps = append(run.Deps, model.Dep{Key: id, Kind: model.DepAfter})
		}
		for _, id := range step.AfterSuccess {
			run.Deps = append(run.Deps, model.Dep{Key: id, Kind: model.DepAfterSuccess})
		}
		for _, dep := range run.Deps {
			children[indices[dep.Key]] = append(children[indices[dep.Key]], i)
		}
		inDegree[i] = len(run.Deps)
		if inDegree[i] == 0 {
			ready = append(ready, i)
		}
		descriptors[i] = run
	}
	ordered := make([]RunStep, 0, len(d.Steps))
	for len(ready) > 0 {
		i := ready[0]
		ready = ready[1:]
		ordered = append(ordered, descriptors[i])
		for _, child := range children[i] {
			inDegree[child]--
			if inDegree[child] == 0 {
				ready = append(ready, child)
			}
		}
		sort.Ints(ready)
	}
	return ordered, nil
}

func expandCWD(raw string) (string, error) {
	expanded := raw
	if expanded == "~" || strings.HasPrefix(expanded, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("expanding home directory for cwd %q: %w", raw, err)
		}
		if expanded == "~" {
			expanded = home
		} else {
			expanded = filepath.Join(home, expanded[2:])
		}
	}
	var err error
	expanded, err = expandEnvVars(expanded, raw)
	if err != nil {
		return "", err
	}
	expanded = filepath.Clean(expanded)
	if !filepath.IsAbs(expanded) {
		return "", fmt.Errorf("cwd %q expanded to non-absolute path %q", raw, expanded)
	}
	return expanded, nil
}

func expandEnvVars(s, raw string) (string, error) {
	if !strings.ContainsRune(s, '$') {
		return s, nil
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] != '$' || i+1 >= len(s) {
			b.WriteByte(s[i])
			i++
			continue
		}
		if s[i+1] == '{' {
			end := strings.IndexByte(s[i+2:], '}')
			if end < 0 {
				return "", fmt.Errorf("unclosed variable reference in cwd %q", raw)
			}
			name := s[i+2 : i+2+end]
			if !isEnvVarName(name) {
				return "", fmt.Errorf("invalid variable name %q in cwd %q", name, raw)
			}
			val, err := lookupNonEmptyEnv(name)
			if err != nil {
				return "", err
			}
			b.WriteString(val)
			i += 2 + end + 1
			continue
		}
		if isEnvVarStart(s[i+1]) {
			end := i + 2
			for end < len(s) && isEnvVarChar(s[end]) {
				end++
			}
			name := s[i+1 : end]
			val, err := lookupNonEmptyEnv(name)
			if err != nil {
				return "", err
			}
			b.WriteString(val)
			i = end
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String(), nil
}

func lookupNonEmptyEnv(name string) (string, error) {
	val, ok := os.LookupEnv(name)
	if !ok {
		return "", fmt.Errorf("environment variable %q is not set", name)
	}
	if val == "" {
		return "", fmt.Errorf("environment variable %q is empty", name)
	}
	return val, nil
}

func isEnvVarName(name string) bool {
	if len(name) == 0 || !isEnvVarStart(name[0]) {
		return false
	}
	for i := 1; i < len(name); i++ {
		if !isEnvVarChar(name[i]) {
			return false
		}
	}
	return true
}

func isEnvVarStart(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_'
}

func isEnvVarChar(c byte) bool {
	return isEnvVarStart(c) || (c >= '0' && c <= '9')
}
