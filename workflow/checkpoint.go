package workflow

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"m31labs.dev/arbiter/expert"
	"m31labs.dev/arbiter/internal/atomicfile"
)

const (
	checkpointSchemaVersion = 1
	checkpointFilename      = "workflow_checkpoint.json"
)

type workflowCheckpoint struct {
	Version  int                              `json:"version"`
	SavedAt  time.Time                        `json:"saved_at"`
	Sources  map[string]checkpointSourceState `json:"sources,omitempty"`
	External map[string][]expert.Fact         `json:"external,omitempty"`
	Arbiters map[string]checkpointArbiter     `json:"arbiters,omitempty"`
}

type checkpointSourceState struct {
	Snapshot  SourceSnapshot `json:"snapshot"`
	LastFacts []expert.Fact  `json:"last_facts,omitempty"`
}

type checkpointArbiter struct {
	Session expert.SessionState `json:"session"`
}

func (r *Runner) saveCheckpoint() error {
	if r == nil || strings.TrimSpace(r.checkpointDir) == "" {
		return nil
	}
	r.mu.RLock()
	r.workflowMu.Lock()
	cp := r.snapshotCheckpointLocked()
	r.workflowMu.Unlock()
	r.mu.RUnlock()
	return r.writeCheckpoint(cp)
}

func (r *Runner) saveCheckpointLocked() error {
	if r == nil || strings.TrimSpace(r.checkpointDir) == "" {
		return nil
	}
	cp := r.snapshotCheckpointLocked()
	return r.writeCheckpoint(cp)
}

func (r *Runner) snapshotCheckpointLocked() workflowCheckpoint {
	cp := workflowCheckpoint{
		Version: checkpointSchemaVersion,
		SavedAt: r.now().UTC(),
	}
	if len(r.sources) > 0 {
		cp.Sources = make(map[string]checkpointSourceState, len(r.sources))
		for target, state := range r.sources {
			if state == nil {
				continue
			}
			cp.Sources[target] = checkpointSourceState{
				Snapshot:  state.SourceSnapshot,
				LastFacts: cloneExpertFacts(state.lastFacts),
			}
		}
	}
	if r.workflow != nil {
		for target, facts := range r.workflow.external {
			if !isRuntimeOwnedSourceTarget(target) {
				continue
			}
			if cp.External == nil {
				cp.External = make(map[string][]expert.Fact)
			}
			cp.External[target] = cloneExpertFacts(facts)
		}
		if len(r.workflow.arbiters) > 0 {
			cp.Arbiters = make(map[string]checkpointArbiter, len(r.workflow.arbiters))
			for _, name := range r.workflow.order {
				arb := r.workflow.arbiters[name]
				if arb == nil || arb.session == nil {
					continue
				}
				cp.Arbiters[name] = checkpointArbiter{
					Session: arb.session.ExportState(),
				}
			}
		}
	}
	return cp
}

func (r *Runner) writeCheckpoint(cp workflowCheckpoint) error {
	dir := strings.TrimSpace(r.checkpointDir)
	if dir == "" {
		return nil
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("create checkpoint dir %s: %w", dir, err)
	}
	data, err := json.MarshalIndent(cp, "", "  ")
	if err != nil {
		return fmt.Errorf("encode checkpoint: %w", err)
	}
	path := filepath.Join(dir, checkpointFilename)
	if err := atomicfile.Write(path, data, 0o600); err != nil {
		return fmt.Errorf("write checkpoint %s: %w", path, err)
	}
	return nil
}

func (r *Runner) restoreCheckpoint() error {
	dir := strings.TrimSpace(r.checkpointDir)
	if dir == "" {
		return nil
	}
	path := filepath.Join(dir, checkpointFilename)
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read checkpoint %s: %w", path, err)
	}
	var cp workflowCheckpoint
	if err := json.Unmarshal(data, &cp); err != nil {
		return fmt.Errorf("decode checkpoint %s: %w", path, err)
	}
	if cp.Version != checkpointSchemaVersion {
		return fmt.Errorf("unsupported checkpoint version %d in %s", cp.Version, path)
	}

	for target, saved := range cp.Sources {
		state, ok := r.sources[target]
		if !ok || state == nil {
			continue
		}
		snap := saved.Snapshot
		snap.Target = target
		if snap.Alias == "" {
			snap.Alias = runtimeAlias(target)
		}
		facts := cloneExpertFacts(saved.LastFacts)
		snap.FactCount = len(facts)
		state.SourceSnapshot = snap
		state.lastFacts = facts
		if len(facts) > 0 {
			if isRuntimeOwnedSourceTarget(target) {
				if err := r.workflow.setRuntimeSourceFacts(target, facts); err != nil {
					return fmt.Errorf("restore runtime source %s: %w", target, err)
				}
			} else {
				if err := r.workflow.SetSourceFacts(target, facts); err != nil {
					return fmt.Errorf("restore source %s: %w", target, err)
				}
			}
		}
	}

	for target, facts := range cp.External {
		if !isRuntimeOwnedSourceTarget(target) {
			continue
		}
		if _, ok := r.workflow.sources[target]; !ok {
			continue
		}
		cloned := cloneExpertFacts(facts)
		if len(cloned) > 0 {
			if err := r.workflow.setRuntimeSourceFacts(target, cloned); err != nil {
				return fmt.Errorf("restore external facts %s: %w", target, err)
			}
			if state, ok := r.sources[target]; ok && state != nil && len(state.lastFacts) == 0 {
				state.lastFacts = cloneExpertFacts(cloned)
				state.FactCount = len(cloned)
			}
		}
	}

	for name, saved := range cp.Arbiters {
		arb, ok := r.workflow.arbiters[name]
		if !ok || arb == nil || arb.session == nil {
			continue
		}
		if err := arb.session.ImportState(saved.Session); err != nil {
			return fmt.Errorf("restore arbiter %s state: %w", name, err)
		}
		arb.checkpoint = arb.session.Checkpoint()
	}

	return nil
}
