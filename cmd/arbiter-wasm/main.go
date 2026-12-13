//go:build js && wasm

package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall/js"
	"time"

	arbiter "m31labs.dev/arbiter"
	"m31labs.dev/arbiter/bundle/wire"
	"m31labs.dev/arbiter/compiler"
	"m31labs.dev/arbiter/expert"
	"m31labs.dev/arbiter/flags"
	"m31labs.dev/arbiter/govern"
	"m31labs.dev/arbiter/overrides"
	"m31labs.dev/arbiter/strategy"
	"m31labs.dev/arbiter/vm"
	"m31labs.dev/arbiter/workflow"
)

const defaultBundleID = "default"

type policySnapshot struct {
	name          string
	version       uint64
	checksum      string
	loadedAt      string
	prog          *arbiter.Program
	flags         *flags.Flags
	expertProg    *expert.Program
	bundleRuleset *compiler.CompiledRuleset
}

var (
	policies      sync.Map // string -> *policySnapshot
	policySeq     atomic.Uint64
	overrideStore = overrides.NewStore()
)

func main() {
	// Compilation, validation, bundles & multi-policy registry
	js.Global().Set("arbiterCheck", js.FuncOf(checkPolicy))
	js.Global().Set("arbiterCompile", js.FuncOf(compilePolicy))
	js.Global().Set("arbiterReload", js.FuncOf(reloadPolicy))
	js.Global().Set("arbiterCompileBundle", js.FuncOf(compileBundle))
	js.Global().Set("arbiterLoadBundle", js.FuncOf(loadBundle))
	js.Global().Set("arbiterPolicyInfo", js.FuncOf(policyInfo))
	js.Global().Set("arbiterListPolicies", js.FuncOf(listPolicies))
	js.Global().Set("arbiterDeletePolicy", js.FuncOf(deletePolicy))

	// Runtime overrides
	js.Global().Set("arbiterApplyOverrides", js.FuncOf(applyOverrides))
	js.Global().Set("arbiterSetRuleOverride", js.FuncOf(setRuleOverride))
	js.Global().Set("arbiterSetFlagOverride", js.FuncOf(setFlagOverride))
	js.Global().Set("arbiterSetStrategyOverride", js.FuncOf(setStrategyOverride))
	js.Global().Set("arbiterGetOverrides", js.FuncOf(getOverrides))

	// Stateless evaluation, batch evaluation & feature flags
	js.Global().Set("arbiterEval", js.FuncOf(evalRules))
	js.Global().Set("arbiterEvalGoverned", js.FuncOf(evalGoverned))
	js.Global().Set("arbiterEvalBatch", js.FuncOf(evalBatch))
	js.Global().Set("arbiterEvalStrategy", js.FuncOf(evalStrategy))
	js.Global().Set("arbiterEvalFlag", js.FuncOf(evalFlag))
	js.Global().Set("arbiterExplainFlag", js.FuncOf(explainFlag))
	js.Global().Set("arbiterAllFlags", js.FuncOf(allFlags))

	// Expert sessions
	js.Global().Set("arbiterStartSession", js.FuncOf(startSession))
	js.Global().Set("arbiterAssertFact", js.FuncOf(assertFact))
	js.Global().Set("arbiterRetractFact", js.FuncOf(retractFact))
	js.Global().Set("arbiterSyncFacts", js.FuncOf(syncFacts))
	js.Global().Set("arbiterSessionFacts", js.FuncOf(sessionFacts))
	js.Global().Set("arbiterRunSession", js.FuncOf(runSession))
	js.Global().Set("arbiterCloseSession", js.FuncOf(closeSession))

	// Capabilities & continuous workflows
	js.Global().Set("arbiterRegisterSource", js.FuncOf(registerSource))
	js.Global().Set("arbiterRegisterSink", js.FuncOf(registerSink))
	js.Global().Set("arbiterRegisterWorker", js.FuncOf(registerWorker))
	js.Global().Set("arbiterCompileWorkflow", js.FuncOf(compileWorkflow))
	js.Global().Set("arbiterReloadWorkflow", js.FuncOf(reloadWorkflow))
	js.Global().Set("arbiterSetSourceFacts", js.FuncOf(setSourceFacts))
	js.Global().Set("arbiterRunWorkflow", js.FuncOf(runWorkflow))
	js.Global().Set("arbiterTickWorkflow", js.FuncOf(tickWorkflow))
	js.Global().Set("arbiterDrainWorkflow", js.FuncOf(drainWorkflow))
	js.Global().Set("arbiterGetCapabilities", js.FuncOf(getCapabilities))
	js.Global().Set("arbiterSourceStates", js.FuncOf(sourceStates))
	js.Global().Set("arbiterSinkStates", js.FuncOf(sinkStates))
	js.Global().Set("arbiterAmbiguousDeliveries", js.FuncOf(ambiguousDeliveries))

	select {}
}

// --- Helpers for single-parse compilation & policy lookup ---

func policyNameFromArgs(args []js.Value, idx int) string {
	if len(args) > idx && !args[idx].IsUndefined() && !args[idx].IsNull() {
		if name := strings.TrimSpace(args[idx].String()); name != "" {
			return name
		}
	}
	return defaultBundleID
}

func loadPolicy(name string) *policySnapshot {
	if name == "" {
		name = defaultBundleID
	}
	v, ok := policies.Load(name)
	if !ok {
		return nil
	}
	return v.(*policySnapshot)
}

func compileAllFromSource(source []byte) (*arbiter.Program, *flags.Flags, *expert.Program, error) {
	parsed, err := arbiter.ParseSource(source)
	if err != nil {
		return nil, nil, nil, err
	}
	full, err := arbiter.CompileFullParsed(parsed)
	if err != nil {
		return nil, nil, nil, err
	}
	prog, err := arbiter.Compile(source)
	if err != nil {
		return nil, nil, nil, err
	}
	flagSet, err := flags.LoadParsed(parsed, full)
	if err != nil {
		return nil, nil, nil, err
	}
	ep, err := expert.CompileParsed(parsed, full)
	if err != nil {
		return nil, nil, nil, err
	}
	return prog, flagSet, ep, nil
}

// --- Compilation, Check, Bundles & Registry ---

func checkPolicy(_ js.Value, args []js.Value) any {
	if len(args) < 1 {
		return jsError("check requires .arb source string")
	}
	source := []byte(args[0].String())
	parsed, err := arbiter.ParseSource(source)
	if err != nil {
		return jsValue(map[string]any{"ok": false, "error": err.Error()})
	}
	full, err := arbiter.CompileFullParsed(parsed)
	if err != nil {
		return jsValue(map[string]any{"ok": false, "error": err.Error()})
	}
	prog, err := arbiter.Compile(source)
	if err != nil {
		return jsValue(map[string]any{"ok": false, "error": err.Error()})
	}
	flagSet, err := flags.LoadParsed(parsed, full)
	if err != nil {
		return jsValue(map[string]any{"ok": false, "error": err.Error()})
	}
	if _, err := expert.CompileParsed(parsed, full); err != nil {
		return jsValue(map[string]any{"ok": false, "error": err.Error()})
	}
	flagCount := flagSet.Count()
	warnings := make([]map[string]any, len(prog.Warnings))
	for i, w := range prog.Warnings {
		warnings[i] = map[string]any{
			"severity": w.Severity,
			"message":  w.Message,
			"line":     w.Line,
			"col":      w.Col,
		}
	}
	rulesCount := 0
	if prog.Ruleset != nil {
		rulesCount = len(prog.Ruleset.Rules)
	}
	strategiesCount := 0
	if prog.Strategies != nil {
		strategiesCount = prog.Strategies.Count()
	}
	return jsValue(map[string]any{
		"ok":         true,
		"rules":      rulesCount,
		"strategies": strategiesCount,
		"flags":      flagCount,
		"warnings":   warnings,
	})
}

func compilePolicy(_ js.Value, args []js.Value) any {
	return compileAndSwap(args)
}

func reloadPolicy(_ js.Value, args []js.Value) any {
	return compileAndSwap(args)
}

func compileAndSwap(args []js.Value) any {
	if len(args) < 1 {
		return jsError("compile requires .arb source string")
	}
	name := policyNameFromArgs(args, 1)
	source := []byte(args[0].String())
	prog, flagSet, ep, err := compileAllFromSource(source)
	if err != nil {
		return jsError(err.Error())
	}

	sum := sha256.Sum256(source)
	snap := &policySnapshot{
		name:       name,
		version:    policySeq.Add(1),
		checksum:   hex.EncodeToString(sum[:]),
		loadedAt:   time.Now().UTC().Format(time.RFC3339Nano),
		prog:       prog,
		flags:      flagSet,
		expertProg: ep,
	}
	policies.Store(name, snap)
	return jsValue(policyInfoMap(snap))
}

func compileBundle(_ js.Value, args []js.Value) any {
	if len(args) < 1 {
		return jsError("compileBundle requires .arb source string")
	}
	source := []byte(args[0].String())
	prog, err := arbiter.Compile(source)
	if err != nil {
		return jsError(err.Error())
	}
	if prog.Ruleset == nil {
		return jsError("compiled program has no ruleset")
	}
	data, err := wire.Marshal(prog.Ruleset)
	if err != nil {
		return jsError(err.Error())
	}
	return jsValue(map[string]any{
		"bundle": base64.StdEncoding.EncodeToString(data),
		"rules":  len(prog.Ruleset.Rules),
	})
}

func loadBundle(_ js.Value, args []js.Value) any {
	if len(args) < 1 {
		return jsError("loadBundle requires a base64-encoded bundle string")
	}
	name := policyNameFromArgs(args, 1)
	raw := args[0].String()
	data, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return jsError(fmt.Sprintf("decode bundle: %v", err))
	}
	rs, err := wire.Unmarshal(data)
	if err != nil {
		return jsError(err.Error())
	}
	sum := sha256.Sum256(data)
	snap := &policySnapshot{
		name:          name,
		version:       policySeq.Add(1),
		checksum:      hex.EncodeToString(sum[:]),
		loadedAt:      time.Now().UTC().Format(time.RFC3339Nano),
		bundleRuleset: rs,
	}
	policies.Store(name, snap)
	return jsValue(policyInfoMap(snap))
}

func policyInfo(_ js.Value, args []js.Value) any {
	name := policyNameFromArgs(args, 0)
	snap := loadPolicy(name)
	if snap == nil {
		return jsValue(map[string]any{
			"name":       name,
			"loaded":     false,
			"version":    0,
			"rules":      0,
			"strategies": 0,
			"flags":      0,
		})
	}
	return jsValue(policyInfoMap(snap))
}

func listPolicies(_ js.Value, _ []js.Value) any {
	var names []string
	byName := make(map[string]*policySnapshot)
	policies.Range(func(k, v any) bool {
		name := k.(string)
		names = append(names, name)
		byName[name] = v.(*policySnapshot)
		return true
	})
	slices.Sort(names)
	out := make([]map[string]any, 0, len(names))
	for _, name := range names {
		out = append(out, policyInfoMap(byName[name]))
	}
	return jsValue(out)
}

func deletePolicy(_ js.Value, args []js.Value) any {
	if len(args) < 1 {
		return jsError("deletePolicy requires policy name")
	}
	name := strings.TrimSpace(args[0].String())
	if name == "" {
		name = defaultBundleID
	}
	_, existed := policies.LoadAndDelete(name)
	return jsValue(map[string]any{"ok": true, "deleted": existed})
}

func policyInfoMap(snap *policySnapshot) map[string]any {
	rulesCount := 0
	strategiesCount := 0
	flagsCount := 0
	warningsCount := 0
	if snap.bundleRuleset != nil {
		rulesCount = len(snap.bundleRuleset.Rules)
	} else if snap.prog != nil {
		if snap.prog.Ruleset != nil {
			rulesCount = len(snap.prog.Ruleset.Rules)
		}
		if snap.prog.Strategies != nil {
			strategiesCount = snap.prog.Strategies.Count()
		}
		warningsCount = len(snap.prog.Warnings)
	}
	if snap.flags != nil {
		flagsCount = snap.flags.Count()
	}
	return map[string]any{
		"name":       snap.name,
		"loaded":     true,
		"version":    snap.version,
		"checksum":   snap.checksum,
		"loadedAt":   snap.loadedAt,
		"rules":      rulesCount,
		"strategies": strategiesCount,
		"flags":      flagsCount,
		"warnings":   warningsCount,
	}
}

// --- Overrides ---

func applyOverrides(_ js.Value, args []js.Value) any {
	if len(args) < 1 {
		return jsError("applyOverrides requires a JSON BundleSnapshot string")
	}
	var bundleSnap overrides.BundleSnapshot
	if err := json.Unmarshal([]byte(args[0].String()), &bundleSnap); err != nil {
		return jsError(fmt.Sprintf("parse overrides: %v", err))
	}
	bundleID := bundleSnap.BundleID
	if bundleID == "" {
		bundleID = defaultBundleID
	}
	snap := overrides.Snapshot{
		Rules:      make(map[string]map[string]overrides.RuleOverride),
		Flags:      make(map[string]map[string]overrides.FlagOverride),
		FlagRules:  make(map[string]map[string]map[int]overrides.FlagRuleOverride),
		Strategies: make(map[string]map[string]map[string]overrides.StrategyOverride),
	}
	if len(bundleSnap.Rules) > 0 {
		snap.Rules[bundleID] = bundleSnap.Rules
	}
	if len(bundleSnap.Flags) > 0 {
		snap.Flags[bundleID] = bundleSnap.Flags
	}
	if len(bundleSnap.FlagRules) > 0 {
		snap.FlagRules[bundleID] = bundleSnap.FlagRules
	}
	if len(bundleSnap.Strategies) > 0 {
		snap.Strategies[bundleID] = bundleSnap.Strategies
	}
	overrideStore.RestoreBundle(bundleID, snap)
	return jsValue(map[string]any{
		"ok":       true,
		"bundleId": bundleID,
	})
}

func setRuleOverride(_ js.Value, args []js.Value) any {
	if len(args) < 3 {
		return jsError("setRuleOverride requires (bundleId, ruleName, jsonOverride)")
	}
	bundleID := strings.TrimSpace(args[0].String())
	if bundleID == "" {
		bundleID = defaultBundleID
	}
	var ov overrides.RuleOverride
	if err := json.Unmarshal([]byte(args[2].String()), &ov); err != nil {
		return jsError(fmt.Sprintf("parse rule override: %v", err))
	}
	if err := overrideStore.SetRule(bundleID, args[1].String(), ov); err != nil {
		return jsError(err.Error())
	}
	return jsValue(map[string]any{"ok": true})
}

func setFlagOverride(_ js.Value, args []js.Value) any {
	if len(args) < 3 {
		return jsError("setFlagOverride requires (bundleId, flagKey, jsonOverride)")
	}
	bundleID := strings.TrimSpace(args[0].String())
	if bundleID == "" {
		bundleID = defaultBundleID
	}
	var ov overrides.FlagOverride
	if err := json.Unmarshal([]byte(args[2].String()), &ov); err != nil {
		return jsError(fmt.Sprintf("parse flag override: %v", err))
	}
	if err := overrideStore.SetFlag(bundleID, args[1].String(), ov); err != nil {
		return jsError(err.Error())
	}
	return jsValue(map[string]any{"ok": true})
}

func setStrategyOverride(_ js.Value, args []js.Value) any {
	if len(args) < 4 {
		return jsError("setStrategyOverride requires (bundleId, strategyName, candidateLabel, jsonOverride)")
	}
	bundleID := strings.TrimSpace(args[0].String())
	if bundleID == "" {
		bundleID = defaultBundleID
	}
	var ov overrides.StrategyOverride
	if err := json.Unmarshal([]byte(args[3].String()), &ov); err != nil {
		return jsError(fmt.Sprintf("parse strategy override: %v", err))
	}
	if err := overrideStore.SetStrategy(bundleID, args[1].String(), args[2].String(), ov); err != nil {
		return jsError(err.Error())
	}
	return jsValue(map[string]any{"ok": true})
}

func getOverrides(_ js.Value, args []js.Value) any {
	bundleID := policyNameFromArgs(args, 0)
	return jsValue(overrideStore.SnapshotForBundle(bundleID))
}

func (s *policySnapshot) ruleset() *compiler.CompiledRuleset {
	if s == nil {
		return nil
	}
	if s.bundleRuleset != nil {
		return s.bundleRuleset
	}
	if s.prog != nil {
		return s.prog.Ruleset
	}
	return nil
}

// --- Stateless Eval, Governed Eval, Batch Eval & Flags ---

type evalRequestOpts struct {
	BundleName string   `json:"bundleName"`
	Tags       []string `json:"tags"`
	Trace      bool     `json:"trace"`
	Governed   *bool    `json:"governed"`
}

func parseEvalOpts(args []js.Value, idx int) (evalRequestOpts, error) {
	var opts evalRequestOpts
	if len(args) <= idx || args[idx].IsUndefined() || args[idx].IsNull() || args[idx].String() == "" {
		return opts, nil
	}
	if err := json.Unmarshal([]byte(args[idx].String()), &opts); err != nil {
		return opts, err
	}
	return opts, nil
}

func evalRules(_ js.Value, args []js.Value) any {
	if len(args) < 1 {
		return jsError("eval requires JSON context string")
	}
	opts, err := parseEvalOpts(args, 1)
	if err != nil {
		return jsError(err.Error())
	}
	name := opts.BundleName
	if name == "" {
		name = defaultBundleID
	}
	snap := loadPolicy(name)
	rs := snap.ruleset()
	if rs == nil {
		return jsError("no compiled bundle — call arbiterCompile or arbiterLoadBundle first")
	}
	prog := snap.prog
	if snap.bundleRuleset != nil {
		prog = &arbiter.Program{Ruleset: rs}
	}
	dc, err := arbiter.DataFromJSON(args[0].String(), prog)
	if err != nil {
		return jsError(err.Error())
	}
	var evalOpts []arbiter.EvalOption
	if len(opts.Tags) > 0 {
		evalOpts = append(evalOpts, arbiter.WithTags(opts.Tags...))
	}
	matched, err := arbiter.Eval(prog, dc, evalOpts...)
	if errors.Is(err, arbiter.ErrGovernanceRequired) {
		if snap.bundleRuleset != nil {
			return jsError("bundle requires governance; call arbiterCompile with policy source, then arbiterEvalGoverned")
		}
		return jsError("rule requires governance; call arbiterEvalGoverned")
	}
	if err != nil {
		return jsError(err.Error())
	}
	return jsMatchedRules(matched)
}

func evalGoverned(_ js.Value, args []js.Value) any {
	if len(args) < 1 {
		return jsError("evalGoverned requires JSON context string")
	}
	opts, err := parseEvalOpts(args, 1)
	if err != nil {
		return jsError(err.Error())
	}
	name := opts.BundleName
	if name == "" {
		name = defaultBundleID
	}
	snap := loadPolicy(name)
	if snap == nil || snap.prog == nil {
		return jsError("no compiled policy — call arbiterCompile first")
	}
	var ctx map[string]any
	if err := json.Unmarshal([]byte(args[0].String()), &ctx); err != nil {
		return jsError(err.Error())
	}
	dc := arbiter.DataFromMap(ctx, snap.prog)
	var evalOpts []arbiter.EvalOption
	if len(opts.Tags) > 0 {
		evalOpts = append(evalOpts, arbiter.WithTags(opts.Tags...))
	}
	matched, trace, err := arbiter.EvalGovernedWithOverrides(snap.prog, dc, snap.prog.Segments, ctx, name, overrideStore, evalOpts...)
	if err != nil {
		return jsError(err.Error())
	}
	if opts.Trace {
		return toJSValue(map[string]any{
			"matched":   matchedRulesList(matched),
			"arbitrace": traceStepsList(trace),
		})
	}
	return jsMatchedRules(matched)
}

func evalBatch(_ js.Value, args []js.Value) any {
	if len(args) < 1 {
		return jsError("evalBatch requires JSON array of contexts")
	}
	opts, err := parseEvalOpts(args, 1)
	if err != nil {
		return jsError(err.Error())
	}
	name := opts.BundleName
	if name == "" {
		name = defaultBundleID
	}
	snap := loadPolicy(name)
	rs := snap.ruleset()
	if rs == nil {
		return jsError("no compiled policy — call arbiterCompile or arbiterLoadBundle first")
	}
	var contexts []map[string]any
	if err := json.Unmarshal([]byte(args[0].String()), &contexts); err != nil {
		return jsError(err.Error())
	}
	governed := true
	if opts.Governed != nil {
		governed = *opts.Governed
	}
	if snap.prog == nil {
		governed = false
	}
	var evalOpts []arbiter.EvalOption
	if len(opts.Tags) > 0 {
		evalOpts = append(evalOpts, arbiter.WithTags(opts.Tags...))
	}

	prog := snap.prog
	if prog == nil {
		prog = &arbiter.Program{Ruleset: rs}
	}

	out := make([]any, len(contexts))
	for i, ctx := range contexts {
		dc := arbiter.DataFromMap(ctx, prog)
		if governed {
			matched, trace, err := arbiter.EvalGovernedWithOverrides(prog, dc, prog.Segments, ctx, name, overrideStore, evalOpts...)
			if err != nil {
				return jsError(fmt.Sprintf("batch item %d: %v", i, err))
			}
			if opts.Trace {
				out[i] = map[string]any{
					"matched":   matchedRulesList(matched),
					"arbitrace": traceStepsList(trace),
				}
			} else {
				out[i] = matchedRulesList(matched)
			}
		} else {
			matched, err := arbiter.Eval(prog, dc, evalOpts...)
			if err != nil {
				return jsError(fmt.Sprintf("batch item %d: %v", i, err))
			}
			out[i] = matchedRulesList(matched)
		}
	}
	return toJSValue(out)
}

func evalStrategy(_ js.Value, args []js.Value) any {
	if len(args) < 2 {
		return jsError("evalStrategy requires strategy name and JSON context string")
	}
	bundleName := policyNameFromArgs(args, 2)
	snap := loadPolicy(bundleName)
	if snap == nil || snap.prog == nil {
		return jsError("no compiled policy — call arbiterCompile first")
	}
	name := args[0].String()
	var ctx map[string]any
	if err := json.Unmarshal([]byte(args[1].String()), &ctx); err != nil {
		return jsError(err.Error())
	}
	result, err := snap.prog.Strategies.EvaluateWithOverrides(name, ctx, bundleName, overrideStore)
	if err != nil {
		return jsError(err.Error())
	}
	return jsStrategyResult(result)
}

func evalFlag(_ js.Value, args []js.Value) any {
	if len(args) < 2 {
		return jsError("evalFlag requires flag key and JSON context string")
	}
	bundleName := policyNameFromArgs(args, 2)
	snap := loadPolicy(bundleName)
	if snap == nil || snap.flags == nil {
		return jsError("no compiled flags — call arbiterCompile first")
	}
	var ctx map[string]any
	if err := json.Unmarshal([]byte(args[1].String()), &ctx); err != nil {
		return jsError(err.Error())
	}
	variant := snap.flags.VariantWithOverrides(bundleName, args[0].String(), ctx, overrideStore)
	return jsValue(variant)
}

func explainFlag(_ js.Value, args []js.Value) any {
	if len(args) < 2 {
		return jsError("explainFlag requires flag key and JSON context string")
	}
	bundleName := policyNameFromArgs(args, 2)
	snap := loadPolicy(bundleName)
	if snap == nil || snap.flags == nil {
		return jsError("no compiled flags — call arbiterCompile first")
	}
	var ctx map[string]any
	if err := json.Unmarshal([]byte(args[1].String()), &ctx); err != nil {
		return jsError(err.Error())
	}
	evaluation := snap.flags.ExplainWithOverrides(bundleName, args[0].String(), ctx, overrideStore)
	return jsValue(evaluation)
}

func allFlags(_ js.Value, args []js.Value) any {
	if len(args) < 1 {
		return jsError("allFlags requires JSON context string")
	}
	bundleName := policyNameFromArgs(args, 1)
	snap := loadPolicy(bundleName)
	if snap == nil || snap.flags == nil {
		return jsError("no compiled flags — call arbiterCompile first")
	}
	var ctx map[string]any
	if err := json.Unmarshal([]byte(args[0].String()), &ctx); err != nil {
		return jsError(err.Error())
	}
	base := snap.flags.AllFlags(ctx)
	out := make(map[string]flags.ServedVariant, len(base))
	for key := range base {
		out[key] = snap.flags.VariantWithOverrides(bundleName, key, ctx, overrideStore)
	}
	return jsValue(out)
}

// --- Expert Sessions ---

var (
	sessions   sync.Map
	sessionSeq atomic.Uint64
)

type sessionHandle struct {
	session *expert.Session
}

func startSession(_ js.Value, args []js.Value) any {
	if len(args) < 1 {
		return jsError("startSession requires JSON envelope string")
	}
	bundleName := policyNameFromArgs(args, 2)
	snap := loadPolicy(bundleName)
	if snap == nil || snap.prog == nil {
		return jsError("no compiled policy — call arbiterCompile first")
	}
	var envelope map[string]any
	if err := json.Unmarshal([]byte(args[0].String()), &envelope); err != nil {
		return jsError(err.Error())
	}
	if snap.expertProg == nil {
		return jsError("policy has no expert rules")
	}
	var facts []expert.Fact
	if len(args) > 1 && !args[1].IsUndefined() && !args[1].IsNull() && args[1].String() != "" {
		if err := json.Unmarshal([]byte(args[1].String()), &facts); err != nil {
			return jsError(fmt.Sprintf("invalid facts: %v", err))
		}
	}
	session := expert.NewSession(snap.expertProg, envelope, facts, expert.Options{})
	id := fmt.Sprintf("session-%d", sessionSeq.Add(1))
	sessions.Store(id, &sessionHandle{session: session})
	return jsValue(map[string]any{"sessionId": id})
}

func assertFact(_ js.Value, args []js.Value) any {
	if len(args) < 2 {
		return jsError("assertFact requires session ID and JSON fact string")
	}
	handle, ok := sessions.Load(args[0].String())
	if !ok {
		return jsError("session not found")
	}
	var fact expert.Fact
	if err := json.Unmarshal([]byte(args[1].String()), &fact); err != nil {
		return jsError(err.Error())
	}
	if err := handle.(*sessionHandle).session.Assert(fact); err != nil {
		return jsError(err.Error())
	}
	return jsValue(map[string]any{"ok": true})
}

func retractFact(_ js.Value, args []js.Value) any {
	if len(args) < 3 {
		return jsError("retractFact requires session ID, fact type, and fact key")
	}
	handle, ok := sessions.Load(args[0].String())
	if !ok {
		return jsError("session not found")
	}
	if err := handle.(*sessionHandle).session.Retract(args[1].String(), args[2].String()); err != nil {
		return jsError(err.Error())
	}
	return jsValue(map[string]any{"ok": true})
}

func syncFacts(_ js.Value, args []js.Value) any {
	if len(args) < 2 {
		return jsError("syncFacts requires session ID and JSON facts array")
	}
	handle, ok := sessions.Load(args[0].String())
	if !ok {
		return jsError("session not found")
	}
	var facts []expert.Fact
	if err := json.Unmarshal([]byte(args[1].String()), &facts); err != nil {
		return jsError(err.Error())
	}
	summary, err := handle.(*sessionHandle).session.SyncFacts(facts)
	if err != nil {
		return jsError(err.Error())
	}
	return jsValue(summary)
}

func sessionFacts(_ js.Value, args []js.Value) any {
	if len(args) < 1 {
		return jsError("sessionFacts requires session ID")
	}
	handle, ok := sessions.Load(args[0].String())
	if !ok {
		return jsError("session not found")
	}
	facts := handle.(*sessionHandle).session.Facts()
	out := make([]map[string]any, len(facts))
	for i, f := range facts {
		out[i] = map[string]any{
			"type":   f.Type,
			"key":    f.Key,
			"fields": f.Fields,
		}
	}
	return jsValue(out)
}

func runSession(_ js.Value, args []js.Value) any {
	if len(args) < 1 {
		return jsError("runSession requires session ID")
	}
	handle, ok := sessions.Load(args[0].String())
	if !ok {
		return jsError("session not found")
	}
	s := handle.(*sessionHandle).session
	result, err := s.Run(context.Background())
	if err != nil {
		return jsError(err.Error())
	}
	return jsExpertResult(result)
}

func closeSession(_ js.Value, args []js.Value) any {
	if len(args) < 1 {
		return jsError("closeSession requires session ID")
	}
	sessions.Delete(args[0].String())
	return jsValue(map[string]any{"ok": true})
}

// --- Capabilities & Continuous Workflows ---

var (
	capMu          sync.Mutex
	sourceHandlers = make(map[string]js.Value)
	sourceCaps     = make(map[string]workflow.SourceCapabilitySpec)
	sinkHandlers   = make(map[arbiter.ArbiterHandlerKind]js.Value)
	sinkCaps       = make(map[arbiter.ArbiterHandlerKind]workflow.HandlerCapabilitySpec)
	workerHandlers = make(map[arbiter.ArbiterHandlerKind]js.Value)
	workerCaps     = make(map[arbiter.ArbiterHandlerKind]workflow.HandlerCapabilitySpec)

	wfMu           sync.Mutex
	activeWorkflow *workflow.Workflow
	activeRunner   *workflow.Runner
)

func registerSource(_ js.Value, args []js.Value) any {
	if len(args) < 2 || args[1].Type() != js.TypeFunction {
		return jsError("registerSource requires (scheme, fn, description?)")
	}
	scheme := strings.TrimSpace(args[0].String())
	if scheme == "" {
		return jsError("source scheme is required")
	}
	desc := ""
	if len(args) > 2 && !args[2].IsUndefined() && !args[2].IsNull() {
		desc = args[2].String()
	}
	capMu.Lock()
	sourceHandlers[scheme] = args[1]
	sourceCaps[scheme] = workflow.SourceCapabilitySpec{
		Owner:       workflow.CapabilityOwnerHost,
		Description: desc,
	}
	capMu.Unlock()
	return jsValue(map[string]any{"ok": true, "scheme": scheme})
}

func registerSink(_ js.Value, args []js.Value) any {
	if len(args) < 2 || args[1].Type() != js.TypeFunction {
		return jsError("registerSink requires (kind, fn, description?)")
	}
	kind := arbiter.ArbiterHandlerKind(strings.TrimSpace(args[0].String()))
	if kind == "" {
		return jsError("sink kind is required")
	}
	desc := ""
	if len(args) > 2 && !args[2].IsUndefined() && !args[2].IsNull() {
		desc = args[2].String()
	}
	capMu.Lock()
	sinkHandlers[kind] = args[1]
	sinkCaps[kind] = workflow.HandlerCapabilitySpec{
		Owner:       workflow.CapabilityOwnerHost,
		Description: desc,
	}
	capMu.Unlock()
	return jsValue(map[string]any{"ok": true, "kind": string(kind)})
}

func registerWorker(_ js.Value, args []js.Value) any {
	if len(args) < 2 || args[1].Type() != js.TypeFunction {
		return jsError("registerWorker requires (kind, fn, description?)")
	}
	kind := arbiter.ArbiterHandlerKind(strings.TrimSpace(args[0].String()))
	if kind == "" {
		return jsError("worker kind is required")
	}
	desc := ""
	if len(args) > 2 && !args[2].IsUndefined() && !args[2].IsNull() {
		desc = args[2].String()
	}
	capMu.Lock()
	workerHandlers[kind] = args[1]
	workerCaps[kind] = workflow.HandlerCapabilitySpec{
		Owner:       workflow.CapabilityOwnerHost,
		Description: desc,
	}
	capMu.Unlock()
	return jsValue(map[string]any{"ok": true, "kind": string(kind)})
}

func compileWorkflow(_ js.Value, args []js.Value) any {
	return compileOrReloadWorkflow(args, false)
}

func reloadWorkflow(_ js.Value, args []js.Value) any {
	return compileOrReloadWorkflow(args, true)
}

func compileOrReloadWorkflow(args []js.Value, reloadExisting bool) any {
	if len(args) < 1 {
		return jsError("compileWorkflow requires .arb source string")
	}
	w, err := workflow.Compile([]byte(args[0].String()), workflow.Options{})
	if err != nil {
		return jsError(err.Error())
	}

	wfMu.Lock()
	defer wfMu.Unlock()

	if reloadExisting && activeRunner != nil {
		if err := activeRunner.Reload(w); err != nil {
			return jsError(err.Error())
		}
		activeWorkflow = w
		return jsValue(map[string]any{
			"reloaded": true,
			"sources":  w.ExternalSources(),
		})
	}

	runner, err := newRunnerForWorkflow(w)
	if err != nil {
		return jsError(err.Error())
	}
	if activeRunner != nil {
		_ = activeRunner.Close()
	}
	activeWorkflow = w
	activeRunner = runner
	return jsValue(map[string]any{
		"reloaded": false,
		"sources":  w.ExternalSources(),
	})
}

func newRunnerForWorkflow(w *workflow.Workflow) (*workflow.Runner, error) {
	capMu.Lock()
	sourcesCopy := make(map[string]js.Value, len(sourceHandlers))
	for k, v := range sourceHandlers {
		sourcesCopy[k] = v
	}
	sourceCapsCopy := make(map[string]workflow.SourceCapabilitySpec, len(sourceCaps))
	for k, v := range sourceCaps {
		sourceCapsCopy[k] = v
	}
	sinksCopy := make(map[arbiter.ArbiterHandlerKind]workflow.OutcomeHandler, len(sinkHandlers))
	for kind, fn := range sinkHandlers {
		handlerFn := fn
		sinksCopy[kind] = workflow.OutcomeHandlerFunc(func(ctx context.Context, delivery workflow.Delivery) error {
			blob, err := json.Marshal(delivery)
			if err != nil {
				return err
			}
			_, err = awaitJS(ctx, handlerFn, string(blob))
			return err
		})
	}
	sinkCapsCopy := make(map[arbiter.ArbiterHandlerKind]workflow.HandlerCapabilitySpec, len(sinkCaps))
	for k, v := range sinkCaps {
		sinkCapsCopy[k] = v
	}
	workersCopy := make(map[arbiter.ArbiterHandlerKind]workflow.WorkerHandler, len(workerHandlers))
	for kind, fn := range workerHandlers {
		workerFn := fn
		workersCopy[kind] = workflow.WorkerHandlerFunc(func(ctx context.Context, inv workflow.WorkerInvocation) (workflow.WorkerExecution, error) {
			payload := map[string]any{
				"worker":   inv.Worker,
				"delivery": inv.Delivery,
			}
			blob, err := json.Marshal(payload)
			if err != nil {
				return workflow.WorkerExecution{}, err
			}
			resVal, err := awaitJS(ctx, workerFn, string(blob))
			if err != nil {
				return workflow.WorkerExecution{}, err
			}
			var exec workflow.WorkerExecution
			if resVal.IsUndefined() || resVal.IsNull() {
				return exec, nil
			}
			var raw string
			if resVal.Type() == js.TypeString {
				raw = resVal.String()
			} else {
				raw = js.Global().Get("JSON").Call("stringify", resVal).String()
			}
			if raw != "" {
				if err := json.Unmarshal([]byte(raw), &exec); err != nil {
					return workflow.WorkerExecution{}, fmt.Errorf("decode worker result: %w", err)
				}
			}
			return exec, nil
		})
	}
	workerCapsCopy := make(map[arbiter.ArbiterHandlerKind]workflow.HandlerCapabilitySpec, len(workerCaps))
	for k, v := range workerCaps {
		workerCapsCopy[k] = v
	}
	capMu.Unlock()

	opts := workflow.RunnerOptions{
		SourceCapabilities:       sourceCapsCopy,
		Handlers:                 sinksCopy,
		SinkCapabilities:         sinkCapsCopy,
		WorkerHandlers:           workersCopy,
		WorkerCapabilities:       workerCapsCopy,
		MaxConcurrentSourceLoads: 1,
		MaxConcurrentDeliveries:  1,
	}
	if len(sourcesCopy) > 0 {
		opts.Loader = func(ctx context.Context, target string) ([]expert.Fact, error) {
			fn, ok := resolveSourceHandler(sourcesCopy, target)
			if !ok {
				return nil, fmt.Errorf("no source handler registered for %q", target)
			}
			resVal, err := awaitJS(ctx, fn, target)
			if err != nil {
				return nil, err
			}
			if resVal.IsUndefined() || resVal.IsNull() {
				return nil, nil
			}
			var raw string
			if resVal.Type() == js.TypeString {
				raw = resVal.String()
			} else {
				raw = js.Global().Get("JSON").Call("stringify", resVal).String()
			}
			if raw == "" {
				return nil, nil
			}
			var facts []expert.Fact
			if err := json.Unmarshal([]byte(raw), &facts); err != nil {
				return nil, fmt.Errorf("decode source facts: %w", err)
			}
			return facts, nil
		}
	}

	return workflow.NewRunner(w, opts)
}

func resolveSourceHandler(handlers map[string]js.Value, target string) (js.Value, bool) {
	if fn, ok := handlers[target]; ok {
		return fn, true
	}
	if idx := strings.Index(target, "://"); idx > 0 {
		scheme := target[:idx]
		if fn, ok := handlers[scheme]; ok {
			return fn, true
		}
		if fn, ok := handlers[scheme+"://"]; ok {
			return fn, true
		}
	}
	return js.Undefined(), false
}

func setSourceFacts(_ js.Value, args []js.Value) any {
	wfMu.Lock()
	w := activeWorkflow
	wfMu.Unlock()
	if w == nil {
		return jsError("no compiled workflow — call arbiterCompileWorkflow first")
	}
	if len(args) < 2 {
		return jsError("setSourceFacts requires source target and JSON facts array")
	}
	var facts []expert.Fact
	if err := json.Unmarshal([]byte(args[1].String()), &facts); err != nil {
		return jsError(err.Error())
	}
	if err := w.SetSourceFacts(args[0].String(), facts); err != nil {
		return jsError(err.Error())
	}
	return jsValue(map[string]any{"ok": true})
}

func runWorkflow(_ js.Value, _ []js.Value) any {
	wfMu.Lock()
	w := activeWorkflow
	wfMu.Unlock()
	if w == nil {
		return jsError("no compiled workflow — call arbiterCompileWorkflow first")
	}
	result, err := w.Run(context.Background())
	if err != nil {
		return jsError(err.Error())
	}
	return jsWorkflowResult(result)
}

func tickWorkflow(_ js.Value, _ []js.Value) any {
	return newJSPromise(func() (any, error) {
		wfMu.Lock()
		runner := activeRunner
		wfMu.Unlock()
		if runner == nil {
			return nil, fmt.Errorf("no compiled workflow — call arbiterCompileWorkflow first")
		}
		res, err := runner.Tick(context.Background())
		if err != nil {
			return nil, err
		}
		return toJSValue(tickResultMap(res)), nil
	})
}

func drainWorkflow(_ js.Value, _ []js.Value) any {
	return newJSPromise(func() (any, error) {
		wfMu.Lock()
		runner := activeRunner
		wfMu.Unlock()
		if runner == nil {
			return nil, fmt.Errorf("no compiled workflow — call arbiterCompileWorkflow first")
		}
		delivered, retried, err := runner.Drain(context.Background())
		if err != nil {
			return nil, err
		}
		return toJSValue(map[string]any{
			"delivered": delivered,
			"retried":   retried,
		}), nil
	})
}

func getCapabilities(_ js.Value, _ []js.Value) any {
	wfMu.Lock()
	runner := activeRunner
	wfMu.Unlock()
	if runner == nil {
		return jsError("no compiled workflow — call arbiterCompileWorkflow first")
	}
	return jsValue(runner.Capabilities())
}

func sourceStates(_ js.Value, _ []js.Value) any {
	wfMu.Lock()
	runner := activeRunner
	wfMu.Unlock()
	if runner == nil {
		return jsError("no compiled workflow — call arbiterCompileWorkflow first")
	}
	return jsValue(runner.SourceStates())
}

func sinkStates(_ js.Value, _ []js.Value) any {
	wfMu.Lock()
	runner := activeRunner
	wfMu.Unlock()
	if runner == nil {
		return jsError("no compiled workflow — call arbiterCompileWorkflow first")
	}
	return jsValue(runner.SinkStates())
}

func ambiguousDeliveries(_ js.Value, _ []js.Value) any {
	wfMu.Lock()
	runner := activeRunner
	wfMu.Unlock()
	if runner == nil {
		return jsError("no compiled workflow — call arbiterCompileWorkflow first")
	}
	return jsValue(runner.AmbiguousDeliveries())
}

// --- Async JS <-> Go Helpers ---

func newJSPromise(fn func() (any, error)) js.Value {
	var handler js.Func
	handler = js.FuncOf(func(_ js.Value, promiseArgs []js.Value) any {
		resolve := promiseArgs[0]
		reject := promiseArgs[1]
		go func() {
			defer handler.Release()
			val, err := fn()
			if err != nil {
				reject.Invoke(js.Global().Get("Error").New(err.Error()))
				return
			}
			resolve.Invoke(val)
		}()
		return nil
	})
	return js.Global().Get("Promise").New(handler)
}

func awaitJS(ctx context.Context, fn js.Value, args ...any) (res js.Value, err error) {
	var callErr error
	func() {
		defer func() {
			if r := recover(); r != nil {
				callErr = fmt.Errorf("js callback panic: %v", r)
			}
		}()
		res = fn.Invoke(args...)
	}()
	if callErr != nil {
		return js.Undefined(), callErr
	}
	if res.IsUndefined() || res.IsNull() || (res.Type() != js.TypeObject && res.Type() != js.TypeFunction) {
		return res, nil
	}
	then := res.Get("then")
	if then.Type() != js.TypeFunction {
		return res, nil
	}

	type outcome struct {
		val js.Value
		err error
	}
	ch := make(chan outcome, 1)
	var onResolve, onReject js.Func
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			onResolve.Release()
			onReject.Release()
		})
	}
	onResolve = js.FuncOf(func(_ js.Value, args []js.Value) any {
		defer release()
		var val js.Value
		if len(args) > 0 {
			val = args[0]
		} else {
			val = js.Undefined()
		}
		select {
		case ch <- outcome{val: val}:
		default:
		}
		return nil
	})
	onReject = js.FuncOf(func(_ js.Value, args []js.Value) any {
		defer release()
		msg := "js promise rejected"
		if len(args) > 0 && !args[0].IsUndefined() && !args[0].IsNull() {
			if args[0].Type() == js.TypeObject && !args[0].Get("message").IsUndefined() {
				msg = args[0].Get("message").String()
			} else {
				msg = args[0].String()
			}
		}
		select {
		case ch <- outcome{err: errors.New(msg)}:
		default:
		}
		return nil
	})

	res.Call("then", onResolve, onReject)
	select {
	case out := <-ch:
		return out.val, out.err
	case <-ctx.Done():
		// Wait for promise settlement or leave callbacks alive until GC rather than
		// releasing them prematurely if the promise resolves/rejects later.
		return js.Undefined(), ctx.Err()
	}
}

// --- JSON Helpers ---

func jsError(msg string) any {
	return map[string]any{"error": msg}
}

func jsValue(data any) any {
	return toJSValue(data)
}

func toJSValue(data any) js.Value {
	blob, err := json.Marshal(data)
	if err != nil {
		return js.ValueOf(map[string]any{"error": err.Error()})
	}
	return js.Global().Get("JSON").Call("parse", string(blob))
}

func matchedRulesList(matched []vm.MatchedRule) []map[string]any {
	results := make([]map[string]any, len(matched))
	for i, m := range matched {
		results[i] = map[string]any{
			"name":   m.Name,
			"action": m.Action,
			"params": m.Params,
		}
	}
	return results
}

func traceStepsList(trace *govern.Arbitrace) []govern.ArbitraceStep {
	if trace == nil {
		return nil
	}
	return trace.Steps
}

func jsMatchedRules(matched []vm.MatchedRule) any {
	return toJSValue(matchedRulesList(matched))
}

func jsStrategyResult(result strategy.Result) any {
	return toJSValue(map[string]any{
		"strategy": result.Strategy,
		"outcome":  result.Outcome,
		"selected": result.Selected,
		"params":   result.Params,
	})
}

func jsExpertResult(result expert.Result) any {
	return toJSValue(expertResultMap(result))
}

func expertResultMap(result expert.Result) map[string]any {
	outcomes := make([]map[string]any, len(result.Outcomes))
	for i, o := range result.Outcomes {
		outcomes[i] = map[string]any{
			"rule":   o.Rule,
			"name":   o.Name,
			"params": o.Params,
		}
	}
	facts := make([]map[string]any, len(result.Facts))
	for i, f := range result.Facts {
		facts[i] = map[string]any{
			"type":   f.Type,
			"key":    f.Key,
			"fields": f.Fields,
		}
	}
	return map[string]any{
		"outcomes":   outcomes,
		"facts":      facts,
		"stopReason": string(result.StopReason),
		"rounds":     result.Rounds,
		"mutations":  result.Mutations,
	}
}

func jsWorkflowResult(result workflow.Result) any {
	return toJSValue(workflowResultMap(result))
}

func workflowResultMap(result workflow.Result) map[string]any {
	arbiters := make(map[string]any, len(result.Arbiters))
	for name, run := range result.Arbiters {
		arbiters[name] = expertResultMap(run.Delta)
	}
	return map[string]any{
		"order":    result.Order,
		"arbiters": arbiters,
	}
}

func tickResultMap(res workflow.TickResult) map[string]any {
	return map[string]any{
		"workflow":  workflowResultMap(res.Workflow),
		"sources":   res.Sources,
		"sinks":     res.Sinks,
		"delivered": res.Delivered,
		"retried":   res.Retried,
		"enqueued":  res.Enqueued,
	}
}
