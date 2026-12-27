package scripts_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A fork repository's own CI splits bazel.yml's unit lane into unit-* shards,
// a runner each. These tests run that side of the workflow (FORK_REPO true),
// with stand-ins for bazel, gh and go.

const forkPinStep = "Unit shard skipped, worker-env pin moved"

type forkShard struct {
	Lane  string `json:"lane"`
	Suite string `json:"suite"`
	Cmd   string `json:"cmd"`
	Jobs  int    `json:"jobs"`
}

// forkUnitShards runs the Lanes step as a fork repository's pull request and
// returns its unit shards.
func forkUnitShards(t *testing.T) []forkShard {
	t.Helper()
	for _, tool := range []string{"bash", "jq"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not on PATH", tool)
		}
	}
	dir := t.TempDir()
	output := filepath.Join(dir, "output")
	out, err := runWorkflowStepScript(t, dir, multiLaneRBEStep(t, readMultiLaneWorkflow(t), "lanes").Run, map[string]string{
		"EVENT": "pull_request", "MODE": "local", "FRESH": "false", "SPLIT_STRICT_PATHS": "false",
		"FORK_REPO": "true", "GITHUB_OUTPUT": output, "GITHUB_STEP_SUMMARY": filepath.Join(dir, "summary"),
	})
	if err != nil {
		t.Fatalf("Lanes step: %v\n%s", err, out)
	}
	lanes, _ := readStepOutput(t, output, "lanes")
	var all []forkShard
	if err := json.Unmarshal([]byte(lanes), &all); err != nil {
		t.Fatalf("lane list %q: %v", lanes, err)
	}
	return slices.DeleteFunc(all, func(s forkShard) bool { return s.Suite != "unit" })
}

func forkShardsJSON(t *testing.T, shards []forkShard) string {
	t.Helper()
	data, err := json.Marshal(shards)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func laneJobStep(t *testing.T, name string) multiLaneStep {
	t.Helper()
	for _, s := range readMultiLaneWorkflow(t).Jobs["lane"].Steps {
		if s.Name == name || s.ID == name {
			return s
		}
	}
	t.Fatalf("%s: the lane job has no step %q", bazelMultiLaneWorkflow, name)
	return multiLaneStep{}
}

// standIns writes each script as an executable in a new directory and returns
// a PATH that finds it first.
func standIns(t *testing.T, scripts map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range scripts {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/usr/bin/env bash\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return dir + string(os.PathListSeparator) + os.Getenv("PATH")
}

func TestForkUnitShardList(t *testing.T) {
	var got []string
	jobs := map[string]int{}
	for _, s := range forkUnitShards(t) {
		got = append(got, s.Lane+": "+s.Cmd)
		jobs[s.Lane] = s.Jobs
	}
	test := "test --config=ci --keep_going"
	want := []string{
		"unit-cmd-gc: " + test + " --norun_validations -- //cmd/gc/...",
		"unit-cmd-gc-nogo: build --keep_going --output_groups=_validation --show_result=20 -- //cmd/gc/...",
		"unit-internal-core: " + test + " -- //internal/api/... //internal/beads/... //internal/runtime/...",
		"unit-internal: " + test + " -- //internal/... -//internal/api/... -//internal/beads/... -//internal/runtime/...",
		"unit-scripts: " + test + " -- //scripts/...",
		"unit-test-tools: " + test + " -- //test/... //tools/...",
		"unit-rest: " + test + " -- //... -//cmd/gc/... -//internal/... -//scripts/... -//test/... -//tools/...",
	}
	if !slices.Equal(got, want) {
		t.Errorf("fork unit shards:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	// Each holds a 12 GB nogo of cmd/gc (test-tools: //tools/darwincheck's
	// darwin build), which no 16 GB runner holds beside a second action.
	for _, lane := range []string{"unit-cmd-gc", "unit-cmd-gc-nogo", "unit-test-tools"} {
		if jobs[lane] != 1 {
			t.Errorf("%s jobs = %d, want 1", lane, jobs[lane])
		}
	}
}

func TestForkUnitShardsCoverEveryTargetAndNogo(t *testing.T) {
	shards := forkUnitShards(t)
	step := laneJobStep(t, "Unit shards cover //...")
	run := func(t *testing.T, list []forkShard, missing string) (string, string, error) {
		t.Helper()
		dir := t.TempDir()
		query := filepath.Join(dir, "query")
		out, err := runWorkflowStepScript(t, dir, step.Run, map[string]string{
			"PATH":      standIns(t, map[string]string{"bazel": `printf '%s\n' "$2" >"$QUERY"; printf '%s' "$MISSING"` + "\n"}),
			"LANE_LIST": forkShardsJSON(t, list), "QUERY": query, "MISSING": missing,
		})
		data, _ := os.ReadFile(query)
		return string(data), out, err
	}

	query, out, err := run(t, shards, "")
	if err != nil {
		t.Fatalf("the fork's own shards: %v\n%s", err, out)
	}
	for _, part := range []string{
		"(set(//cmd/gc/...) - set())",
		"(set(//internal/...) - set(//internal/api/... //internal/beads/... //internal/runtime/...))",
		"(set(//test/... //tools/...) - set())",
		"(set(//...) - set(//cmd/gc/... //internal/... //scripts/... //test/... //tools/...))",
	} {
		if !strings.Contains(query, part) {
			t.Errorf("query %q lacks %q", query, part)
		}
	}
	if _, out, err := run(t, shards, "//new:target_test"); err == nil {
		t.Errorf("a target in no shard passed:\n%s", out)
	}
	noNogo := slices.DeleteFunc(slices.Clone(shards), func(s forkShard) bool { return s.Lane == "unit-cmd-gc-nogo" })
	if _, out, err := run(t, noNogo, ""); err == nil || !strings.Contains(out, "no unit shard runs nogo on //cmd/gc/...") {
		t.Errorf("without the nogo shard: %v, want the step to say //cmd/gc/... has no nogo\n%s", err, out)
	}
}

func TestForkUnitShardTestStepKeepsFlagsBeforeTheTargets(t *testing.T) {
	shards := forkUnitShards(t)
	step := laneJobStep(t, "test")
	for _, shard := range shards {
		dir := t.TempDir()
		args := filepath.Join(dir, "args")
		if err := os.Mkdir(filepath.Join(dir, "unit-memory"), 0o755); err != nil {
			t.Fatal(err)
		}
		jobs := ""
		if shard.Jobs != 0 {
			jobs = "1"
		}
		out, err := runWorkflowStepScript(t, dir, step.Run, map[string]string{
			// sleep fails at once, which ends the memory sampler's loop.
			"PATH": standIns(t, map[string]string{"bazel": `printf '%s\n' "$@" >"$ARGS"` + "\n", "sleep": "exit 1\n"}),
			"ARGS": args, "CMD": shard.Cmd, "MODE": "local", "LANE": shard.Lane, "SUITE": shard.Suite,
			"SHARD_JOBS": jobs, "EVIDENCE_ONLY": "false",
			"RUNNER_TEMP": dir, "GITHUB_STEP_SUMMARY": filepath.Join(dir, "summary"),
		})
		if err != nil {
			t.Fatalf("%s: %v\n%s", shard.Lane, err, out)
		}
		data, err := os.ReadFile(args)
		if err != nil {
			t.Fatal(err)
		}
		got := strings.Split(strings.TrimSpace(string(data)), "\n")
		flags, targets, _ := strings.Cut(shard.Cmd, " -- ")
		end := slices.Index(got, "--")
		if end < 0 || !slices.Equal(got[end+1:], strings.Fields(targets)) {
			t.Errorf("%s: bazel %q, want the targets %q after --", shard.Lane, got, targets)
			continue
		}
		wantJobs := "--jobs=2"
		if jobs != "" {
			wantJobs = "--jobs=1"
		}
		for _, flag := range append(strings.Fields(flags), wantJobs, "--experimental_build_event_upload_strategy=local") {
			if !slices.Contains(got[:end], flag) {
				t.Errorf("%s: bazel %q, want %s before --", shard.Lane, got, flag)
			}
		}
	}
}

func TestForkUnitVerdict(t *testing.T) {
	shards := forkUnitShards(t)
	job := readMultiLaneWorkflow(t).Jobs["unit-result"]
	if len(job.Steps) != 1 {
		t.Fatalf("%s: want a unit-result job with one step", bazelMultiLaneWorkflow)
	}
	type jobStep struct {
		Name       string `json:"name"`
		Conclusion string `json:"conclusion"`
	}
	type apiJob struct {
		Name       string    `json:"name"`
		Conclusion string    `json:"conclusion"`
		Steps      []jobStep `json:"steps"`
	}
	for _, c := range []struct {
		name, rbe, shardConclusion, bazelStep, pinStep string
		missing                                        bool
		want                                           string
		pass                                           bool
	}{
		{name: "green", shardConclusion: "success", bazelStep: "success", want: "exit 0 (every shard green)", pass: true},
		{name: "red", shardConclusion: "failure", bazelStep: "failure", want: "exit 1 (1 shard(s) red)"},
		{name: "lost runner", shardConclusion: "failure", want: "no verdict (1 shard(s) lost, cancelled or skipped, 0 red)"}, //nolint:misspell // GitHub spells its conclusion this way
		{name: "cancelled", shardConclusion: "cancelled", bazelStep: "cancelled", want: "no verdict (1 shard(s) lost"},       //nolint:misspell // GitHub spells its conclusion this way
		{name: "skipped", shardConclusion: "skipped", bazelStep: "skipped", want: "no verdict (1 shard(s) lost"},
		{name: "missing", missing: true, want: "no verdict (1 shard(s) lost"},
		{name: "moved pin", shardConclusion: "success", bazelStep: "skipped", pinStep: "success", want: "no verdict (this change moves the worker-env pin"},
		{name: "no execution mode", rbe: "failure", shardConclusion: "success", bazelStep: "success", want: "no verdict (execution mode job: failure)"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var response strings.Builder
			for i, shard := range shards {
				// Every shard but the first is green; the first is the case's.
				conclusion, bazelStep := "success", "success"
				if i == 0 {
					if c.missing {
						continue
					}
					conclusion, bazelStep = c.shardConclusion, c.bazelStep
				}
				pin := "skipped"
				if i == 0 && c.pinStep != "" {
					pin = c.pinStep
				}
				verb, _, _ := strings.Cut(shard.Cmd, " ")
				steps := []jobStep{{forkPinStep, pin}}
				if bazelStep != "" {
					steps = append(steps, jobStep{"bazel " + verb + " --config=ci", bazelStep})
				}
				data, err := json.Marshal(apiJob{"bazel / " + shard.Lane, conclusion, steps})
				if err != nil {
					t.Fatal(err)
				}
				response.Write(data)
			}
			dir := t.TempDir()
			jobs := filepath.Join(dir, "jobs.json")
			if err := os.WriteFile(jobs, []byte(response.String()), 0o644); err != nil {
				t.Fatal(err)
			}
			rbe := c.rbe
			if rbe == "" {
				rbe = "success"
			}
			out, err := runWorkflowStepScript(t, dir, job.Steps[0].Run, map[string]string{
				"PATH": standIns(t, map[string]string{"gh": `cat "$JOBS"` + "\n"}),
				"JOBS": jobs, "RBE": rbe, "LANE_LIST": forkShardsJSON(t, shards),
				"RUN_ID": "1", "RUN_ATTEMPT": "1", "GITHUB_REPOSITORY": "someone/gascity",
				"GITHUB_STEP_SUMMARY": filepath.Join(dir, "summary"),
			})
			if (err == nil) != c.pass || !strings.Contains(out, "bazel / unit: "+c.want) {
				t.Errorf("err %v, want pass=%v and %q:\n%s", err, c.pass, c.want, out)
			}
		})
	}
}

// A skipped job is still a check, so no two jobs may share a name in either
// repository: upstream's unit leg is "bazel / unit", as is a fork's verdict.
func TestBazelJobNamesAreUniqueUpstreamAndOnAFork(t *testing.T) {
	wf := readMultiLaneWorkflow(t)
	upstream := multiLaneRBEStep(t, wf, "lanes")
	for _, c := range []struct{ repo, owner, fork string }{
		{"upstream", gastownhallOwnerID, "false"},
		{"fork", "31337", "true"},
	} {
		dir := t.TempDir()
		output := filepath.Join(dir, "output")
		out, err := runWorkflowStepScript(t, dir, upstream.Run, map[string]string{
			"EVENT": "workflow_dispatch", "MODE": "local", "FRESH": "false", "SPLIT_STRICT_PATHS": "false",
			"FORK_REPO": c.fork, "GITHUB_OUTPUT": output, "GITHUB_STEP_SUMMARY": filepath.Join(dir, "summary"),
		})
		if err != nil {
			t.Fatalf("Lanes step: %v\n%s", err, out)
		}
		list, _ := readStepOutput(t, output, "lanes")
		var lanes []forkShard
		if err := json.Unmarshal([]byte(list), &lanes); err != nil {
			t.Fatalf("lane list %q: %v", list, err)
		}
		seen := map[string]string{}
		add := func(id, name string) {
			if other, ok := seen[name]; ok {
				t.Errorf("%s: jobs %s and %s are both named %q", c.repo, other, id, name)
			}
			seen[name] = id
		}
		for id, job := range wf.Jobs {
			switch {
			case id == "lane":
				for _, lane := range lanes {
					add("lane "+lane.Lane, strings.ReplaceAll(job.Name, "${{ matrix.lane }}", lane.Lane))
				}
			case job.Name == "":
				add(id, id)
			case strings.Contains(job.Name, "matrix."):
				add(id, job.Name)
			default:
				add(id, interpolateGH(t, job.Name, map[string]string{"github.repository_owner_id": c.owner}))
			}
		}
	}
}

func TestForkUnitShardsRunNoBazelOnAMovedPin(t *testing.T) {
	guard := "steps.worker-env.outputs.pin-moved != 'true'"
	for _, name := range []string{"bazel", "Unit shards cover //...", "Measure the heaviest compile alone", "test"} {
		if got := laneJobStep(t, name).If; !strings.Contains(got, guard) {
			t.Errorf("step %q if = %q, want it guarded by %q", name, got, guard)
		}
	}
	want := "matrix.suite == 'unit' && steps.worker-env.outputs.pin-moved == 'true'"
	if got := laneJobStep(t, forkPinStep).If; got != want {
		t.Errorf("step %q if = %q, want %q", forkPinStep, got, want)
	}
}

func TestShardBalanceReadsTheForkUnitShards(t *testing.T) {
	var step multiLaneStep
	for _, s := range readMultiLaneWorkflow(t).Jobs["bep-summary"].Steps {
		if s.Name == "Shard balance" {
			step = s
		}
	}
	if step.Run == "" {
		t.Fatalf("%s: bep-summary has no Shard balance step", bazelMultiLaneWorkflow)
	}
	script := interpolateGH(t, step.Run, map[string]string{"github.run_attempt": "2"})
	for _, shards := range [][]string{nil, {"unit-internal", "unit-rest"}} {
		dir := t.TempDir()
		var want []string
		for _, shard := range shards {
			bep := filepath.Join(dir, "bazel-bep", "bazel-bep-"+shard+"-2", "bazel-bep.json")
			if err := os.MkdirAll(filepath.Dir(bep), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(bep, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			want = append(want, bep)
		}
		args := filepath.Join(dir, "args")
		out, err := runWorkflowStepScript(t, dir, "set -u\n"+script, map[string]string{
			"PATH": standIns(t, map[string]string{"go": `printf '%s\n' "$@" >"$ARGS"` + "\n"}),
			"ARGS": args, "RUNNER_TEMP": dir, "GITHUB_STEP_SUMMARY": filepath.Join(dir, "summary"),
		})
		if err != nil {
			t.Fatalf("shards %q: %v\n%s", shards, err, out)
		}
		data, err := os.ReadFile(args)
		if err != nil {
			t.Fatal(err)
		}
		got := strings.Split(strings.TrimSpace(string(data)), "\n")
		for _, bep := range want {
			if !slices.Contains(got, bep) {
				t.Errorf("shard balance args %q lack %s", got, bep)
			}
		}
		// Go stops reading flags at the first file name.
		flagAt := slices.Index(got, "--allow-missing")
		fileAt := slices.IndexFunc(got, func(a string) bool { return strings.HasSuffix(a, ".json") })
		if flagAt < 0 || flagAt > fileAt {
			t.Errorf("shards %q: shard balance args %q want --allow-missing before the first file", shards, got)
		}
		if slices.ContainsFunc(got, func(a string) bool { return strings.Contains(a, "unit-*") || a == "" }) {
			t.Errorf("shards %q: shard balance args %q hold an unmatched glob or an empty argument", shards, got)
		}
	}
}
