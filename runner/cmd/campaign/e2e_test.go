//go:build !windows

package main

// End-to-end tests: the real campaign binary, exec'd against a temp BENCH_ROOT
// with a fake toolchain on PATH and a stub standing in for stellar-rpc. Nothing
// else in this repo proves the pieces compose — config, plan, executor, bundle
// writers, resume, and the epilogue — and scenario ConverterOverBundle proves
// the bundle they produce is one converter/convert.py can convert, which is the
// cross-repo contract these benchmarks exist to keep.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stellar/stellar-rpc-benchmarks/runner/internal/memlimit"
	"github.com/stellar/stellar-rpc-benchmarks/runner/internal/plan"
)

// stubCommit is what the fake git resolves every ref to and what the stub
// binary reports as its build identity; the two must agree or the converter
// warns about a commit mismatch. stubSha8 is the short sha every derived path
// carries.
const (
	stubCommit = "0123456789abcdef0123456789abcdef01234567"
	stubSha8   = "01234567"
)

// waitTimeout caps every poll in this file: a regression that stops a campaign
// from reaching a leg should fail the test in seconds, not hang the suite.
// runTimeout does the same for a whole campaign invocation, and killGrace is
// how long a killed group has to release the output pipe before Wait gives up
// on it.
const (
	waitTimeout = 30 * time.Second
	runTimeout  = 60 * time.Second
	killGrace   = 5 * time.Second
)

// legNames are the timed legs the e2e config produces, in plan order: two reps
// of each ingest tier, then a query leg per endpoint type per rep, because each
// type is paced at its own arrival rate.
var legNames = append(
	[]string{
		"ingest-cold-sac-6000-c1-run1", "ingest-cold-sac-6000-c1-run2",
		"ingest-hot-sac-6000-c1-run1", "ingest-hot-sac-6000-c1-run2",
	},
	append(queryLegNames("cold"), queryLegNames("hot")...)...,
)

// queryLegNames is one query tier's legs for the e2e config, in plan order.
func queryLegNames(tier string) []string {
	var names []string
	for rep := 1; rep <= 2; rep++ {
		for _, qtype := range plan.QueryTypes() {
			names = append(names, fmt.Sprintf("query-%s-sac-6000-c1-%s-run%d", tier, qtype, rep))
		}
	}
	return names
}

var reBundleName = regexp.MustCompile(`^e2e-` + stubSha8 + `-[0-9]{8}T[0-9]{6}Z$`)

func TestE2E(t *testing.T) {
	work := t.TempDir()
	bin := buildCampaign(t, work)
	cfgPath := absPath(t, filepath.Join("testdata", "e2e-campaign.toml"))

	// ConverterOverBundle converts the bundle HappyPath produced, so the two
	// share it through the parent test rather than each running a campaign.
	var happyBundle string

	t.Run("HappyPath", func(t *testing.T) {
		sc := newScenario(t, bin, filepath.Join(work, "happy"), cfgPath)
		code, out := sc.run(t, "run", sc.cfg, "--no-preflight")
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; output:\n%s", code, out)
		}
		bundle := sc.bundle(t)
		happyBundle = bundle

		if name := filepath.Base(bundle); !reBundleName.MatchString(name) {
			t.Errorf("bundle name = %q, want e2e-<sha8>-<stamp>", name)
		}
		// The untimed prep dir the golden freeze wrote, and the eight timed legs.
		mustExist(t, filepath.Join(bundle, "golden-sac-6000-c1"))
		for _, leg := range legNames {
			dir := filepath.Join(bundle, leg)
			for _, f := range []string{"driver.csv", "run.json", "leg.json"} {
				mustExist(t, filepath.Join(dir, f))
			}
			l := readLeg(t, dir)
			if l.ExitCode != 0 {
				t.Errorf("%s: leg.json exit_code = %d, want 0", leg, l.ExitCode)
			}
			if want := []string{"bench", strings.SplitN(leg, "-", 2)[0]}; len(l.Argv) < 3 || !slices.Equal(l.Argv[1:3], want) {
				t.Errorf("%s argv = %v, want the %v command", leg, l.Argv, want)
			}
		}
		for _, f := range []string{"plan.json", "binary.txt", "machine-metadata.txt", "campaign.log"} {
			mustExist(t, filepath.Join(bundle, f))
		}

		meta := readMetadata(t, bundle)
		if meta.Campaign.GoMemLimit == nil {
			t.Error("metadata.json has no campaign.gomemlimit")
		}
		if meta.FinishedAt == "" {
			t.Error("metadata.json has no finished_at")
		}
		if meta.Status != "finished" {
			t.Errorf("metadata.json status = %q, want finished", meta.Status)
		}
		// Absent, not false: the manifest omits resumed entirely on a campaign
		// that ran in one session.
		if raw := readFile(t, filepath.Join(bundle, "metadata.json")); strings.Contains(raw, `"resumed"`) {
			t.Errorf("metadata.json records resumed on a fresh campaign:\n%s", raw)
		}

		// Both query suites read a store this campaign built: the cold suite
		// the cold store the cell's cold ingest left behind, not the cold tree
		// banked inside the golden dataset, and the hot suite the hot DB.
		coldStore := filepath.Join(sc.root, "scratch", "sac-6000", "1")
		coldQuery := readLeg(t, filepath.Join(bundle, "query-cold-sac-6000-c1-txhash-run2"))
		if want := "--cold-dir=" + coldStore; !slices.Contains(coldQuery.Argv, want) {
			t.Errorf("query-cold-sac-6000-c1-txhash-run2 argv = %v, want it to carry %s",
				coldQuery.Argv, want)
		}
		// The cold store is post-cleaned by the cell's last cold query leg —
		// the last leg that reads it — and the hot DB is deliberately kept,
		// because nothing in this campaign has finished reading it.
		mustNotExist(t, coldStore)
		mustExist(t, filepath.Join(sc.root, "hot", "sac-6000", "1"))
	})

	t.Run("KillMidLegResume", func(t *testing.T) {
		sc := newScenario(t, bin, filepath.Join(work, "resume"), cfgPath)
		sc.setControl("hang ingest-hot-sac-6000-c1-run2")

		proc := sc.start(t, "run", sc.cfg, "--no-preflight")
		bundle := waitForBundle(t, sc.root)
		killed := filepath.Join(bundle, "ingest-hot-sac-6000-c1-run2")
		waitFor(t, "the hung leg's out dir", func() bool { return exists(killed) })
		// The whole process group: the stub's sleep must die with the runner.
		proc.terminate()
		if s := proc.out.String(); !strings.Contains(s, "ingest-hot-sac-6000-c1-run2") {
			t.Fatalf("killed before the campaign reached the hung leg; output:\n%s", s)
		}

		sc.setControl("")
		code, resumeOut := sc.run(t, "run", sc.cfg, "--no-preflight", "--resume", bundle)
		if code != 0 {
			t.Fatalf("resume exit code = %d, want 0; output:\n%s", code, resumeOut)
		}

		log := readFile(t, filepath.Join(bundle, "campaign.log"))
		for _, want := range []string{
			"session start",
			"session resume",
			"resume: ingest-cold-sac-6000-c1-run1 already complete — skipping",
			"resume: ingest-hot-sac-6000-c1-run2 is a partial leg — wiping and re-running",
		} {
			if !strings.Contains(log, want) {
				t.Errorf("campaign.log missing %q", want)
			}
		}
		if got := readLeg(t, killed).ExitCode; got != 0 {
			t.Errorf("re-run leg exit_code = %d, want 0", got)
		}
		// The cold query legs come after the hot ingest legs, so the killed
		// session never reached them: the resume runs them against the cold
		// store the first session's cold ingest left on disk, whose leg it
		// skips as already complete. A cold ingest that post-cleaned its store
		// would strand them here.
		for _, leg := range queryLegNames("cold") {
			if got := readLeg(t, filepath.Join(bundle, leg)).ExitCode; got != 0 {
				t.Errorf("%s: leg.json exit_code = %d, want 0", leg, got)
			}
		}
		meta := readMetadata(t, bundle)
		if !meta.Campaign.Resumed {
			t.Error("metadata.json does not record resumed")
		}
		if meta.Status != "finished" {
			t.Errorf("metadata.json status = %q, want finished", meta.Status)
		}
	})

	t.Run("FailedLegKeepGoing", func(t *testing.T) {
		sc := newScenario(t, bin, filepath.Join(work, "failed"), cfgPath)
		// The last hot rep: query-hot depends on it, so its failure is what
		// takes the hot query suite down with it.
		sc.setControl("fail ingest-hot-sac-6000-c1-run2")

		code, out := sc.run(t, "run", sc.cfg, "--no-preflight")
		if code == 0 {
			t.Fatalf("exit code = 0, want nonzero; output:\n%s", out)
		}
		bundle := sc.bundle(t)
		log := readFile(t, filepath.Join(bundle, "campaign.log"))
		want := []string{"== campaign summary:"}
		// Every query-hot leg of the cell goes down with it, one per type per rep.
		for _, leg := range queryLegNames("hot") {
			want = append(want, "skipping "+leg+": needs ingest-hot-sac-6000-c1-run2")
		}
		for _, w := range want {
			if !strings.Contains(log, w) {
				t.Errorf("campaign.log missing %q", w)
			}
		}
		// A hot failure must not take the cold query suite with it: it needs
		// nothing the failed leg produced.
		for _, leg := range queryLegNames("cold") {
			if got := readLeg(t, filepath.Join(bundle, leg)).ExitCode; got != 0 {
				t.Errorf("%s: leg.json exit_code = %d, want 0", leg, got)
			}
		}
		mustNotExist(t, filepath.Join(bundle, "query-hot-sac-6000-c1-ledgers-run1"))

		failed := filepath.Join(bundle, "ingest-hot-sac-6000-c1-run2")
		leg := readLeg(t, failed)
		if leg.ExitCode != 1 || leg.Error == "" {
			t.Errorf("failed leg.json = exit_code %d, error %q; want exit_code 1 with an error",
				leg.ExitCode, leg.Error)
		}
		if inv := readFile(t, filepath.Join(failed, "run.json")); !strings.Contains(inv, `"error": "induced failure"`) {
			t.Errorf("failed leg's run.json carries no error:\n%s", inv)
		}

		meta := readMetadata(t, bundle)
		if meta.Status != "failed" {
			t.Errorf("metadata.json status = %q, want failed", meta.Status)
		}
		if meta.FinishedAt == "" {
			t.Error("a failed campaign's metadata.json has no finished_at")
		}
	})

	t.Run("FailedColdIngestSkipsColdQueries", func(t *testing.T) {
		sc := newScenario(t, bin, filepath.Join(work, "failed-cold"), cfgPath)
		// The last cold rep: the cold query legs read the store it leaves
		// behind, so its failure is what takes the cold query suite down —
		// the mirror image of FailedLegKeepGoing's hot failure.
		sc.setControl("fail ingest-cold-sac-6000-c1-run2")

		code, out := sc.run(t, "run", sc.cfg, "--no-preflight")
		if code == 0 {
			t.Fatalf("exit code = 0, want nonzero; output:\n%s", out)
		}
		bundle := sc.bundle(t)
		log := readFile(t, filepath.Join(bundle, "campaign.log"))
		for _, leg := range queryLegNames("cold") {
			if want := "skipping " + leg + ": needs ingest-cold-sac-6000-c1-run2"; !strings.Contains(log, want) {
				t.Errorf("campaign.log missing %q", want)
			}
			// Skipped, not attempted against a store that is not there.
			mustNotExist(t, filepath.Join(bundle, leg))
		}
		// A cold failure must not take the hot suite down with it: it reads
		// the hot DB, which this campaign still ingested.
		for _, leg := range queryLegNames("hot") {
			if got := readLeg(t, filepath.Join(bundle, leg)).ExitCode; got != 0 {
				t.Errorf("%s: leg.json exit_code = %d, want 0", leg, got)
			}
		}

		failed := filepath.Join(bundle, "ingest-cold-sac-6000-c1-run2")
		if leg := readLeg(t, failed); leg.ExitCode != 1 || leg.Error == "" {
			t.Errorf("failed leg.json = exit_code %d, error %q; want exit_code 1 with an error",
				leg.ExitCode, leg.Error)
		}
		// The failed cell keeps its cold store: post-cleaning runs only on
		// success, and no cold query leg ran to free it, so whatever the leg
		// managed to write is there to diagnose. The next campaign's pre-clean
		// is what wipes it.
		mustExist(t, filepath.Join(sc.root, "scratch", "sac-6000", "1"))
	})

	t.Run("ResumeRefusesEditedConfig", func(t *testing.T) {
		// The resume runs from a copy: editing the file the operator passed must
		// leave the bundle's stored copy — what the guard compares against —
		// untouched.
		original := readFile(t, cfgPath)
		working := filepath.Join(work, "edited-cfg")
		mkdirAll(t, working)
		copyPath := filepath.Join(working, "e2e-campaign.toml")
		writeFile(t, copyPath, original)

		sc := newScenario(t, bin, filepath.Join(work, "edited"), copyPath)
		if code, out := sc.run(t, "run", sc.cfg, "--no-preflight"); code != 0 {
			t.Fatalf("exit code = %d, want 0; output:\n%s", code, out)
		}
		bundle := sc.bundle(t)

		writeFile(t, copyPath, original+"\n# an operator edit between sessions\n")
		code, out := sc.run(t, "run", sc.cfg, "--no-preflight", "--resume", bundle)
		if code != 1 {
			t.Fatalf("resume exit code = %d, want 1; output:\n%s", code, out)
		}
		if !strings.Contains(out, "--resume: the config differs") {
			t.Errorf("output does not refuse the edited config:\n%s", out)
		}
		if stored := readFile(t, filepath.Join(bundle, "e2e-campaign.toml")); stored != original {
			t.Errorf("the bundle's stored config changed:\n%s", stored)
		}
	})

	t.Run("LegacyCLI", func(t *testing.T) {
		sc := newScenario(t, bin, filepath.Join(work, "legacy"), cfgPath)
		sc.cli = "legacy"
		code, out := sc.run(t, "run", sc.cfg, "--no-preflight")
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; output:\n%s", code, out)
		}
		bundle := sc.bundle(t)
		for _, leg := range legNames {
			dir := filepath.Join(bundle, leg)
			mustExist(t, filepath.Join(dir, "invocation.json"))
			mustNotExist(t, filepath.Join(dir, "run.json"))
			argv := readLeg(t, dir).Argv
			if want := "bench-" + strings.SplitN(leg, "-", 2)[0]; len(argv) < 2 || argv[1] != want {
				t.Errorf("%s argv = %v, want the legacy %s command", leg, argv, want)
			}
		}
		convertBundle(t, bundle)
	})

	t.Run("DataDirCLI", func(t *testing.T) {
		sc := newScenario(t, bin, filepath.Join(work, "datadir"), cfgPath)
		sc.cli = "data-dir"
		code, out := sc.run(t, "run", sc.cfg, "--no-preflight")
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; output:\n%s", code, out)
		}
		bundle := sc.bundle(t)
		var p plan.Plan
		if err := json.Unmarshal([]byte(readFile(t, filepath.Join(bundle, "plan.json"))), &p); err != nil {
			t.Fatalf("plan.json: %v", err)
		}
		if p.BuildTarget != plan.BuildStellarRPC || p.QueryCLI != plan.QueryCLIDataDir {
			t.Errorf("plan.json build_target = %q, query_cli = %q; want %q, %q",
				p.BuildTarget, p.QueryCLI, plan.BuildStellarRPC, plan.QueryCLIDataDir)
		}
		for _, leg := range legNames {
			dir := filepath.Join(bundle, leg)
			argv := readLeg(t, dir).Argv
			group := strings.SplitN(leg, "-", 2)[0]
			if want := []string{"--enable-rpcv2", "bench", group}; len(argv) < 4 || !slices.Equal(argv[1:4], want) {
				t.Errorf("%s argv = %v, want it to start %v", leg, argv, want)
			}
			if group == "query" {
				for _, f := range []string{"latency.csv", "scenarios.csv", "run.json"} {
					mustExist(t, filepath.Join(dir, f))
				}
			}
		}
		coldStore := filepath.Join(sc.root, "scratch", "sac-6000", "1")
		cold := readLeg(t, filepath.Join(bundle, "query-cold-sac-6000-c1-txhash-run2")).Argv
		for _, want := range []string{"--data-dir=" + coldStore, "--evict-page-cache=true"} {
			if !slices.Contains(cold, want) {
				t.Errorf("query-cold-sac-6000-c1-txhash-run2 argv = %v, want it to carry %s", cold, want)
			}
		}

		ledgers := readLeg(t, filepath.Join(bundle, "query-hot-sac-6000-c1-ledgers-run1")).Argv
		if !slices.Contains(ledgers, "--ledgers-limit=1") {
			t.Errorf("query-hot-sac-6000-c1-ledgers-run1 argv = %v, want --ledgers-limit=1", ledgers)
		}
		if meta := readFile(t, filepath.Join(bundle, "metadata.json")); !strings.Contains(meta, `"query_ledgers_limit": 1`) {
			t.Errorf("metadata.json does not record query_ledgers_limit 1:\n%s", meta)
		}

		var run struct {
			Campaign struct {
				QueryCLI          string `json:"query_cli"`
				QueryLedgersLimit int    `json:"query_ledgers_limit"`
			} `json:"campaign"`
			Queries map[string]map[string]map[string]map[string]any `json:"queries"`
		}
		if err := json.Unmarshal([]byte(readFile(t, convertBundle(t, bundle))), &run); err != nil {
			t.Fatalf("converted run: %v", err)
		}
		if run.Campaign.QueryCLI != "data-dir" || run.Campaign.QueryLedgersLimit != 1 {
			t.Errorf("converted campaign.query_cli = %q, query_ledgers_limit = %d; want data-dir, 1",
				run.Campaign.QueryCLI, run.Campaign.QueryLedgersLimit)
		}
		for _, tier := range []string{"cold", "hot"} {
			txhash := run.Queries[tier]["sac-6000-c1"]["txhash"]
			if txhash["verdict_sla"] == nil {
				t.Errorf("converted %s txhash carries no SLA verdict: %v", tier, txhash)
			}
		}
		if setup := run.Queries["cold"]["sac-6000-c1"]["setup"]; setup["evict"] == nil || setup["open"] == nil {
			t.Errorf("converted cold setup = %v, want open and evict rows", setup)
		}
	})

	t.Run("FailedColdQueryKeepsTheStoreForResume", func(t *testing.T) {
		sc := newScenario(t, bin, filepath.Join(work, "coldkeep"), cfgPath)
		// An early type of the last rep: the cell's later legs still succeed.
		failing := "query-cold-sac-6000-c1-ledgers-run2"
		sc.setControl("fail " + failing)
		coldStore := filepath.Join(sc.root, "scratch", "sac-6000", "1")

		code, out := sc.run(t, "run", sc.cfg, "--no-preflight")
		if code == 0 {
			t.Fatalf("exit code = 0, want nonzero; output:\n%s", out)
		}
		bundle := sc.bundle(t)
		if got := readLeg(t, filepath.Join(bundle, "query-cold-sac-6000-c1-events-run2")).ExitCode; got != 0 {
			t.Errorf("the cell's last cold query leg exit_code = %d, want 0", got)
		}
		mustExist(t, filepath.Join(coldStore, "ledgers", "chunk-0001.stub"))

		// The resume skips the complete cold ingest and re-runs the failed leg
		// against the store it kept, then frees the store.
		sc.setControl("")
		code, out = sc.run(t, "run", sc.cfg, "--no-preflight", "--resume", bundle)
		if code != 0 {
			t.Fatalf("resume exit code = %d, want 0; output:\n%s", code, out)
		}
		for _, want := range []string{
			"resume: ingest-cold-sac-6000-c1-run2 already complete",
			"resume: " + failing + " failed in an earlier session",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("resume output missing %q:\n%s", want, out)
			}
		}
		if got := readLeg(t, filepath.Join(bundle, failing)).ExitCode; got != 0 {
			t.Errorf("%s after resume: exit_code = %d, want 0", failing, got)
		}
		mustNotExist(t, coldStore)
	})

	t.Run("IngestOnlyMultiChunkBSBAtADataDirRef", func(t *testing.T) {
		// The empty --cold-out-dir rule is bench ingest's, so it holds without
		// query legs too.
		cfg := filepath.Join(work, "bsb-multi.toml")
		writeFile(t, cfg, `name = "e2e"
ingest = "cold"
query = false
runs = 1

[[dataset]]
name = "mainnet"
kind = "bsb-s3"
location = "s3://bucket/prefix"
chunks = [4, 5]
`)
		sc := newScenario(t, bin, filepath.Join(work, "bsbmulti"), cfg)
		sc.cli = "data-dir"
		code, out := sc.run(t, "run", sc.cfg, "--no-preflight")
		if code == 0 {
			t.Fatalf("exit code = 0, want a refusal; output:\n%s", out)
		}
		if want := "dataset 'mainnet' is bsb-s3 with 2 chunks"; !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
		mustNotExist(t, filepath.Join(sc.root, "bin", "stellar-rpc-"+stubSha8))
	})

	t.Run("SharedLibsMissing", func(t *testing.T) {
		sc := newScenario(t, bin, filepath.Join(work, "nolibs"), cfgPath)
		if err := os.RemoveAll(filepath.Join(sc.home, ".rocksdb")); err != nil {
			t.Fatal(err)
		}
		code, out := sc.run(t, "run", sc.cfg, "--no-preflight")
		if code == 0 {
			t.Fatalf("exit code = 0, want a failed build; output:\n%s", out)
		}
		for _, want := range []string{"librocksdb.so is missing", "run bootstrap.sh with SRC_REF=" + stubCommit} {
			if !strings.Contains(out, want) {
				t.Errorf("output missing %q:\n%s", want, out)
			}
		}
		mustNotExist(t, filepath.Join(sc.root, "bin", "stellar-rpc-"+stubSha8))
	})

	t.Run("QueryCampaignOnACommitWithoutTheQueryBench", func(t *testing.T) {
		sc := newScenario(t, bin, filepath.Join(work, "noquery"), cfgPath)
		sc.noQuery = true
		code, out := sc.run(t, "run", sc.cfg, "--no-preflight")
		if code == 0 {
			t.Fatalf("exit code = 0, want a failure; output:\n%s", out)
		}
		if !strings.Contains(out, "has no query bench") {
			t.Errorf("output does not name the missing query bench:\n%s", out)
		}
		// It fails before the build: no binary, no bundle.
		mustNotExist(t, filepath.Join(sc.root, "bin", "stellar-rpc-"+stubSha8))
		mustNotExist(t, filepath.Join(sc.root, "results"))

		code, out = sc.run(t, "plan", sc.cfg)
		if code != 0 || !strings.Contains(out, "has no query bench") {
			t.Errorf("plan: exit code = %d, want 0 with a note; output:\n%s", code, out)
		}
	})

	t.Run("StorageOnACommitWithoutStorageConfig", func(t *testing.T) {
		cfg := filepath.Join(work, "storage-cfg", "e2e-campaign.toml")
		mkdirAll(t, filepath.Dir(cfg))
		writeFile(t, cfg, withStorage(readFile(t, cfgPath), filepath.Join(work, "volume")))
		sc := newScenario(t, bin, filepath.Join(work, "nostorage"), cfg)
		code, out := sc.run(t, "run", sc.cfg, "--no-preflight")
		if code == 0 {
			t.Fatalf("exit code = 0, want a refusal; output:\n%s", out)
		}
		want := "which ref 'feature/full-history' (" + stubCommit + ") does not have"
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
		// It fails before the build: no binary, no bundle.
		mustNotExist(t, filepath.Join(sc.root, "bin", "stellar-rpc-"+stubSha8))
		mustNotExist(t, filepath.Join(sc.root, "results"))

		code, out = sc.run(t, "plan", sc.cfg)
		if code != 0 || !strings.Contains(out, want) {
			t.Errorf("plan: exit code = %d, want 0 with a note; output:\n%s", code, out)
		}
	})

	t.Run("ConverterOverBundle", func(t *testing.T) {
		if happyBundle == "" {
			t.Skip("HappyPath produced no bundle to convert")
		}
		convertBundle(t, happyBundle)
	})

	t.Run("TarFailureGatesPublish", func(t *testing.T) {
		// A publish-configured campaign whose tar fails: the tarball is the
		// artifact publish uploads, so publish must not be reached.
		cfgBody := strings.Replace(readFile(t, cfgPath), "[[dataset]]",
			"publish_uri = \"gs://e2e-bucket/results\"\n\n[[dataset]]", 1)
		cfgCopy := filepath.Join(work, "publish-cfg", "e2e-campaign.toml")
		mkdirAll(t, filepath.Dir(cfgCopy))
		writeFile(t, cfgCopy, cfgBody)

		sc := newScenario(t, bin, filepath.Join(work, "tarfail"), cfgCopy)
		sc.breakTar()

		code, out := sc.run(t, "run", sc.cfg, "--no-preflight")
		if code != 1 {
			t.Fatalf("exit code = %d, want 1; output:\n%s", code, out)
		}
		bundle := sc.bundle(t)
		log := readFile(t, filepath.Join(bundle, "campaign.log"))
		for _, want := range []string{"warning: tar failed", "skipping publish: tar failed"} {
			if !strings.Contains(log, want) {
				t.Errorf("campaign.log missing %q", want)
			}
		}
		if strings.Contains(log, "published:") {
			t.Errorf("campaign.log reports a publish after a failed tar:\n%s", log)
		}
		// tar is the epilogue's archiver, not a leg: the legs all passed, and
		// the status is theirs.
		if meta := readMetadata(t, bundle); meta.Status != "finished" {
			t.Errorf("metadata.json status = %q, want finished", meta.Status)
		}
	})
}

// ------------------------------------------------------------------ scenario

// scenario is one campaign's world: its own BENCH_ROOT, its own control file,
// and a fake toolchain on PATH ahead of the real one, so git, make, and (when a
// test asks for it) tar answer the way that scenario needs while the real sh,
// mv, and python3 stay reachable.
type scenario struct {
	bin     string   // the campaign binary under test
	cfg     string   // the config path passed on the CLI
	root    string   // BENCH_ROOT
	control string   // STUB_RPC_CONTROL
	cli     string   // STUB_RPC_CLI: legacy makes the clone a pre-#1105 commit, data-dir a post-#1123 one
	noQuery bool     // STUB_RPC_NO_QUERY: the clone's commit has no query bench
	home    string   // HOME, which holds the shared native libs unless a test removes them
	path    []string // dirs prepended to PATH, in order
}

// convertBundle runs the real converter over bundle and fails the test unless
// it writes a run JSON.
func convertBundle(t *testing.T, bundle string) string {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available")
	}
	convert := absPath(t, filepath.Join("..", "..", "..", "converter", "convert.py"))
	outDir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), runTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, python, convert, bundle,
		"--run-id", "e2e-test", "--run-name", "E2E", "--run-date", "2026-08-01",
		"--dataset-kind", "synthetic", "--out-dir", outDir)
	// Warnings are expected: the golden-* prep dirs are dataset preparation,
	// and the converter says so every time it skips them.
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("convert.py: %v\n%s", err, out)
	}
	path := filepath.Join(outDir, "e2e-test.json")
	mustExist(t, path)
	return path
}

func newScenario(t *testing.T, bin, root, cfg string) *scenario {
	t.Helper()
	sc := &scenario{bin: bin, cfg: cfg, root: root, control: filepath.Join(root, "control"), home: filepath.Join(root, "home")}
	// A build-rpc-v2 build checks for the shared libraries bootstrap.sh
	// installs before it runs make.
	for _, lib := range []string{".zstd/lib/libzstd.so", ".rocksdb/lib/librocksdb.so"} {
		mkdirAll(t, filepath.Dir(filepath.Join(sc.home, lib)))
		writeFile(t, filepath.Join(sc.home, lib), "")
	}
	// The build clone is a black box to the runner: a .git is all EnsureSrc and
	// ResolveRef look for before handing the work to git, which is fake here.
	src := filepath.Join(root, "src")
	mkdirAll(t, filepath.Join(src, ".git"))
	writeFile(t, sc.control, "")

	stubs := filepath.Join(root, "toolchain")
	mkdirAll(t, stubs)
	writeExec(t, filepath.Join(stubs, "git"), fmt.Sprintf(`#!/bin/sh
# Fake git: every rev-parse resolves to one fixed commit, and the clone,
# fetch, reset, and checkout the runner drives are no-ops. The bench CLI probes
# (git grep for a command's Use: line or a Makefile target) answer as a commit
# of the STUB_RPC_CLI shape would: bench-ingest and bench-query exist only on a
# legacy commit, the tiered root query command only on a bench one, the
# data-dir query command and the build-stellar-rpc binary only on a data-dir
# one, and STUB_RPC_NO_QUERY removes the query bench from any of them.
grep=
for arg in "$@"; do
	if [ "$arg" = rev-parse ]; then
		echo %s
		exit 0
	fi
	if [ "$arg" = grep ]; then grep=1; fi
done
[ -n "$grep" ] || exit 0
for arg in "$@"; do
	case $arg in
	*'^build-native-libs:'*) [ "${STUB_RPC_CLI:-}" = data-dir ]; exit ;;
	*'^build-rpc-v2:'*) [ "${STUB_RPC_CLI:-}" != data-dir ]; exit ;;
	*'^build-stellar-rpc:'*) [ "${STUB_RPC_CLI:-}" = data-dir ]; exit ;;
	*requireEmptyDir*) [ "${STUB_RPC_CLI:-}" = data-dir ]; exit ;;
	*newBenchCommand*) [ "${STUB_RPC_CLI:-}" = data-dir ] && [ -z "${STUB_RPC_NO_QUERY:-}" ]; exit ;;
	*'"bench-ingest"'*) [ "${STUB_RPC_CLI:-}" = legacy ]; exit ;;
	*'"bench-query"'*) [ "${STUB_RPC_CLI:-}" = legacy ] && [ -z "${STUB_RPC_NO_QUERY:-}" ]; exit ;;
	*'"query"'*) [ -z "${STUB_RPC_CLI:-}" ] && [ -z "${STUB_RPC_NO_QUERY:-}" ]; exit ;;
	esac
done
exit 1
`, stubCommit))
	writeExec(t, filepath.Join(stubs, "make"), fmt.Sprintf(`#!/bin/sh
# Fake make: build-rpc-v2 and build-stellar-rpc install the stub binary where
# the real target leaves it, for the runner's own mv to move into the versioned
# path. Every other target succeeds without doing anything.
src=
prev=
binary=
for arg in "$@"; do
	if [ "$prev" = -C ]; then src=$arg; fi
	if [ "$arg" = build-rpc-v2 ]; then binary=stellar-rpc-v2; fi
	if [ "$arg" = build-stellar-rpc ]; then binary=stellar-rpc; fi
	prev=$arg
done
[ -n "$binary" ] || exit 0
cp %s "$src/$binary"
chmod +x "$src/$binary"
`, absPath(t, filepath.Join("testdata", "stub-rpc.sh"))))
	sc.path = []string{stubs}

	// Every campaign tars its bundle into /tmp, a path the plan owns; take the
	// tarball with the scenario rather than leaving it behind.
	t.Cleanup(func() {
		bundles, _ := filepath.Glob(filepath.Join(root, "results", "*"))
		for _, b := range bundles {
			os.Remove("/tmp/bench-results-" + filepath.Base(b) + ".tgz")
		}
	})
	return sc
}

// setControl rewrites the stub's control file. An empty body clears it.
func (sc *scenario) setControl(body string) {
	if body != "" {
		body += "\n"
	}
	if err := os.WriteFile(sc.control, []byte(body), 0o644); err != nil {
		panic(err)
	}
}

// breakTar puts a failing tar ahead of everything else on PATH, for the one
// scenario that needs the archiver to fail.
func (sc *scenario) breakTar() {
	dir := filepath.Join(sc.root, "broken-tar")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		panic(err)
	}
	body := "#!/bin/sh\necho 'tar: stub failure' >&2\nexit 1\n"
	if err := os.WriteFile(filepath.Join(dir, "tar"), []byte(body), 0o755); err != nil {
		panic(err)
	}
	sc.path = append([]string{dir}, sc.path...)
}

func (sc *scenario) env() []string {
	var env []string
	for _, kv := range os.Environ() {
		switch {
		case strings.HasPrefix(kv, "PATH="),
			strings.HasPrefix(kv, "BENCH_ROOT="),
			// PUBLISH_URI would give `campaign publish` a destination the
			// scenario never asked for.
			strings.HasPrefix(kv, "PUBLISH_URI="),
			strings.HasPrefix(kv, "HOME="),
			strings.HasPrefix(kv, "STUB_RPC_"):
		default:
			env = append(env, kv)
		}
	}
	path := append(append([]string{}, sc.path...), os.Getenv("PATH"))
	return append(env,
		"PATH="+strings.Join(path, string(os.PathListSeparator)),
		"BENCH_ROOT="+sc.root,
		"HOME="+sc.home,
		"STUB_RPC_CONTROL="+sc.control,
		"STUB_RPC_COMMIT="+stubCommit,
		"STUB_RPC_CLI="+sc.cli,
		"STUB_RPC_NO_QUERY="+map[bool]string{true: "1"}[sc.noQuery],
	)
}

// run executes the campaign binary to completion, returning its exit code and
// its combined output. The campaign gets its own process group and a deadline:
// a runner that wedges fails this test rather than the suite.
func (sc *scenario) run(t *testing.T, args ...string) (int, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), runTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, sc.bin, args...)
	cmd.Env = sc.env()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// The group, not the leader: the stub's children hold the output pipe, and
	// killing only the campaign would leave them writing into it.
	cmd.Cancel = func() error { killGroup(cmd); return nil }
	cmd.WaitDelay = killGrace
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("campaign did not finish within %s; output:\n%s", runTimeout, out)
	}
	code := 0
	if err != nil {
		code = cmd.ProcessState.ExitCode()
	}
	return code, string(out)
}

// started is one running campaign: the output it is still writing, and the one
// call that ends it.
type started struct {
	out *syncBuffer
	// terminate SIGKILLs the whole process group and reaps it, at most once.
	// Signalling a group twice is not safe: after the first call reaps the
	// leader the kernel may hand that PGID to an unrelated process, and the
	// second signal would land on it.
	terminate func()
}

// start launches the campaign in its own process group, so a test can kill the
// runner and everything it spawned the way an operator's ^C would not.
func (sc *scenario) start(t *testing.T, args ...string) *started {
	t.Helper()
	cmd := exec.Command(sc.bin, args...)
	cmd.Env = sc.env()
	buf := &syncBuffer{}
	cmd.Stdout, cmd.Stderr = buf, buf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = killGrace
	if err := cmd.Start(); err != nil {
		t.Fatalf("start campaign: %v", err)
	}
	var once sync.Once
	proc := &started{out: buf, terminate: func() {
		once.Do(func() {
			killGroup(cmd)
			_ = cmd.Wait()
		})
	}}
	// Whatever ends this test — a passing kill, or a poll deadline that fails
	// it before the kill — the campaign and its sleeping stub die with it.
	t.Cleanup(proc.terminate)
	return proc
}

// killGroup SIGKILLs a started command's whole process group.
func killGroup(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}

// bundle is the single results directory this scenario produced.
func (sc *scenario) bundle(t *testing.T) string {
	t.Helper()
	hits, err := filepath.Glob(filepath.Join(sc.root, "results", "e2e-*"))
	if err != nil || len(hits) != 1 {
		t.Fatalf("results dirs = %v (err %v), want exactly one", hits, err)
	}
	return hits[0]
}

// waitForBundle polls for the results directory of a campaign that is still
// running.
func waitForBundle(t *testing.T, root string) string {
	t.Helper()
	var found string
	waitFor(t, "the results directory", func() bool {
		hits, _ := filepath.Glob(filepath.Join(root, "results", "e2e-*"))
		if len(hits) == 1 {
			found = hits[0]
			return true
		}
		return false
	})
	return found
}

// waitFor polls cond until it holds or waitTimeout expires.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(waitTimeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for %s", waitTimeout, what)
}

// syncBuffer is a bytes.Buffer a test may read while the child process is still
// writing into it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// ------------------------------------------------------------------- helpers

func buildCampaign(t *testing.T, dir string) string {
	t.Helper()
	bin := filepath.Join(dir, "campaign")
	out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput()
	if err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	return bin
}

// legJSON is the runner's completion sentinel, read back the way an operator
// diagnosing a bundle would.
type legJSON struct {
	Argv     []string `json:"argv"`
	ExitCode int      `json:"exit_code"`
	Error    string   `json:"error"`
}

func readLeg(t *testing.T, dir string) legJSON {
	t.Helper()
	var leg legJSON
	readJSON(t, filepath.Join(dir, "leg.json"), &leg)
	return leg
}

// metadataJSON is the sliver of the bundle manifest these tests assert on.
type metadataJSON struct {
	Campaign struct {
		Resumed    bool               `json:"resumed"`
		GoMemLimit *memlimit.Resolved `json:"gomemlimit"`
	} `json:"campaign"`
	FinishedAt string `json:"finished_at"`
	Status     string `json:"status"`
}

func readMetadata(t *testing.T, bundle string) metadataJSON {
	t.Helper()
	var meta metadataJSON
	readJSON(t, filepath.Join(bundle, "metadata.json"), &meta)
	return meta
}

func readJSON(t *testing.T, path string, into any) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if err := json.Unmarshal(b, into); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func writeExec(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func mkdirAll(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir -p %s: %v", dir, err)
	}
}

func absPath(t *testing.T, path string) string {
	t.Helper()
	abs, err := filepath.Abs(path)
	if err != nil {
		t.Fatalf("abs %s: %v", path, err)
	}
	return abs
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func mustExist(t *testing.T, path string) {
	t.Helper()
	if !exists(path) {
		t.Errorf("missing: %s", path)
	}
}

func mustNotExist(t *testing.T, path string) {
	t.Helper()
	if exists(path) {
		t.Errorf("present, want absent: %s", path)
	}
}
