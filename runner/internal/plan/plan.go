package plan

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/stellar/stellar-rpc-benchmarks/runner/internal/config"
	"github.com/stellar/stellar-rpc-benchmarks/runner/internal/packgen"
)

// SchemaVersion is the version of the plan.json contract. Additive changes
// (new fields, new step kinds) keep the version; a change that breaks a
// consumer bumps it.
const SchemaVersion = 1

// Step kinds.
const (
	KindBuild   = "build"
	KindDataset = "dataset"
	KindLeg     = "leg"
	KindTarball = "tarball"
	KindPublish = "publish"
	KindCleanup = "cleanup"
)

// queryTypes are the endpoint types the query suites benchmark, in the order
// their legs run. Each type gets a leg of its own because the rate it is paced
// at differs per type, and one invocation drives one rate.
var queryTypes = []string{"ledgers", "txpage", "txhash", "events"}

// QueryTypes is queryTypes for callers that have to resolve a rate per type
// before they can build a plan. It is a copy: the leg order is the plan's.
func QueryTypes() []string {
	return slices.Clone(queryTypes)
}

// BenchCLI is the command shape the stellar-rpc binary under test answers to.
type BenchCLI string

const (
	// BenchCLIRoot is `bench ingest|query <tier>` with run.json, from
	// stellar-rpc#1105 on. It is the zero value's meaning too.
	BenchCLIRoot BenchCLI = "bench"
	// BenchCLILegacy is the `bench-ingest|bench-query <tier>` shape of older
	// refs, which write invocation.json.
	BenchCLILegacy BenchCLI = "legacy"
)

// QueryCLI is the shape of the query bench in the stellar-rpc binary under
// test.
type QueryCLI string

const (
	// QueryCLITiered is `query cold|hot` (`bench-query cold|hot` on a legacy
	// CLI), which reads a cold tree or a hot DB named per tier. It is the zero
	// value's meaning too.
	QueryCLITiered QueryCLI = "tiered"
	// QueryCLIDataDir is `query --data-dir`, from stellar-rpc#1070 on: it reads
	// the dataset a bench ingest wrote and takes the tier from that dataset's
	// catalog.
	QueryCLIDataDir QueryCLI = "data-dir"
)

// BuildTarget is the Makefile target that builds the binary under test.
type BuildTarget string

const (
	// BuildRPCV2 is `make build-rpc-v2`: a stellar-rpc-v2 binary linked against
	// shared RocksDB and zstd. It is the zero value's meaning too.
	BuildRPCV2 BuildTarget = "build-rpc-v2"
	// BuildStellarRPC is `make build-stellar-rpc`, which writes a stellar-rpc
	// binary. Before stellar-rpc#1123 it links the shared libraries, and on the
	// refs that predate build-rpc-v2 that binary is the bench binary itself.
	// From #1123 on (StaticLibs) it links RocksDB and zstd statically and runs
	// rpcv2, and so the bench commands, only under --enable-rpcv2.
	BuildStellarRPC BuildTarget = "build-stellar-rpc"
)

// PackGeneration names the on-disk pack format a stellar-rpc commit reads, a
// packgen registry name such as "packs-v5", which is also the path segment of
// the dataset trees in that format.
type PackGeneration string

// staticLibHomes point a static build at its zstd and RocksDB archives, which
// the Makefile builds there when they are missing. They are apart from ~/.zstd
// and ~/.rocksdb because those hold the shared libraries the older builds
// link, and the static install scripts refuse a prefix that holds a shared
// library. runner/bootstrap.sh uses the same paths. Make expands $(HOME)
// itself.
var staticLibHomes = []string{"ZSTD_HOME=$(HOME)/.zstd-static", "ROCKSDB_HOME=$(HOME)/.rocksdb-static"}

// sharedLibsCheck is the build step's first command for a ref that links the
// shared libraries: it fails before make, naming the fix, when ~/.zstd or
// ~/.rocksdb lacks them, which is the state a box bootstrapped for a static ref
// is in. %s is the commit.
const sharedLibsCheck = `for lib in "$HOME/.zstd/lib/libzstd" "$HOME/.rocksdb/lib/librocksdb"; do ` +
	`[ -e "$lib.so" ] || [ -e "$lib.dylib" ] || { echo "error: $lib.so is missing: this ref links the ` +
	`shared native libs; run bootstrap.sh with SRC_REF=%s first" >&2; exit 1; }; done`

// rpcv2Check is the build step's last command for a static build: it fails the
// build, rather than every leg, when the binary at $1 refuses --enable-rpcv2.
const rpcv2Check = `out=$("$1" --enable-rpcv2 version 2>&1); case $out in *"not available in this build"*) ` +
	`echo "error: $1 refuses --enable-rpcv2 ($out); build it with make build-stellar-rpc RPCV2=true ` +
	`(stellar-rpc#1136)" >&2; exit 1;; esac`

// Inputs carries everything about the environment that Build would otherwise
// have to discover for itself. Keeping them in a struct is what makes Build
// pure: the caller resolves the ref, reads the clock, and picks the storage
// root, so a test can pin all three.
type Inputs struct {
	BenchRoot   string // e.g. /mnt/nvme/bench
	BuiltCommit string // full sha the ref resolved to, or the ref itself in placeholder mode
	Sha8        string // 8-hex short sha ("deadbeef" placeholder when unresolvable)
	Stamp       string // UTC, e.g. 20260101T000000Z
	// QueryRates is the arrival rate every query leg is paced at: dataset name →
	// query type → the RPS ladder for that cell. The CLI resolves it from
	// docs/targets.json before calling Build, which is what keeps the phase
	// floors out of this package and Build pure. Nil when the campaign has no
	// query legs.
	QueryRates map[string]map[string][]float64
	// QueryDuration is how long each query leg holds its rate, as a Go duration.
	// Empty when the campaign has no query legs.
	QueryDuration string
	// QueryLedgersLimit is the getLedgers page size a data-dir ledgers leg
	// passes as --ledgers-limit, from targets.json's
	// query_load.ledgers_page_campaign; 0 leaves the bench's default. The
	// tiered shapes ignore it, so their runs keep the span they always had.
	QueryLedgersLimit int
	// BenchCLI is the command shape of the built commit; empty means
	// BenchCLIRoot. The CLI probes it from the build clone (run.DetectBenchCLI).
	BenchCLI BenchCLI
	// QueryCLI is the query bench shape of the built commit; empty means
	// QueryCLITiered (run.DetectQueryCLI).
	QueryCLI QueryCLI
	// BuildTarget is the built commit's Makefile target; empty means
	// BuildRPCV2 (run.DetectBuildTarget).
	BuildTarget BuildTarget
	// StaticLibs reports that the build links RocksDB and zstd statically and
	// that the binary needs --enable-rpcv2 (run.DetectBuildTarget).
	StaticLibs bool
	// RPCV2BuildFlag reports that the built commit's Makefile takes RPCV2,
	// which from stellar-rpc#1136 on must be true for the binary to accept
	// --enable-rpcv2 (run.DetectRPCV2BuildFlag).
	RPCV2BuildFlag bool
	// EmptyColdOutDir reports that the built commit's bench ingest cold refuses
	// a non-empty --cold-out-dir (run.DetectEmptyColdOutDir).
	EmptyColdOutDir bool
	// StorageConfigFlag reports that the built commit's bench ingest and bench
	// query take --storage-config (run.DetectStorageConfigFlag).
	StorageConfigFlag bool
	// PackGeneration is the pack format the built commit reads; empty means
	// unknown, and then no dataset location is rewritten
	// (run.DetectPackGeneration).
	PackGeneration PackGeneration
	// PackMarker names the registry markers that chose PackGeneration.
	PackMarker string
}

// Step is one unit of scheduling, skipping, and failure. Argv is a *list* of
// commands because a build or a dataset preparation runs several external
// commands that only make sense together — bash ran them inside one function,
// and a campaign that stopped between two of them would leave a half-built
// binary or a half-fetched pack tree. A timed leg always has exactly one
// command: the measurement is the process.
type Step struct {
	ID    string            `json:"id"`
	Kind  string            `json:"kind"`  // build|dataset|leg|cleanup|tarball|publish
	Timed bool              `json:"timed"` // true only for benchmark legs
	Argv  [][]string        `json:"argv"`  // external commands, in order
	Env   map[string]string `json:"env,omitempty"`
	// OutDir is a leg's --out directory: where the bench subcommand writes
	// driver.csv and run.json (invocation.json before stellar-rpc#1066), and
	// what the executor inspects to decide whether a resumed leg is already
	// finished.
	OutDir string `json:"out_dir,omitempty"`
	// PreClean lists directories to rm -rf before the step runs, so every leg
	// starts from a known-empty scratch or hot DB and every dataset
	// materializes onto bare ground. It is the single source of truth for those
	// wipes: the executor removes exactly this list, and the dry run prints it.
	PreClean []string `json:"pre_clean,omitempty"`
	// PostClean lists directories to rm -rf after the step succeeds, and all
	// that a cleanup step does once its needs succeeded. This is a
	// deliberate change from bash, which only cleaned before the next rep and
	// so left the final rep's cold scratch on disk for the rest of the
	// campaign; freeing it immediately keeps peak disk to one cell's worth.
	PostClean []string `json:"post_clean,omitempty"`
	Needs     []string `json:"needs,omitempty"` // step ids
	// PublishURI is the destination root a publish step uploads to. It is not
	// an argv: the publish subcommand owns the destination checks and the
	// cloud tooling, so the plan records the intent and nothing more.
	PublishURI string       `json:"publish_uri,omitempty"`
	Dataset    *DatasetSpec `json:"dataset,omitempty"` // dataset steps only
	// StorageConfig is the --storage-config file an ingest leg of a campaign
	// with [storage] writes before its command runs.
	StorageConfig *StorageConfig `json:"storage_config,omitempty"`
}

// StorageConfig is a --storage-config file: at Path, a [storage] table that
// places each store of one leg's dataset.
type StorageConfig struct {
	Path    string            `json:"path"`
	Storage map[string]string `json:"storage"`
}

// DatasetSpec is what the executor needs to run the .partial dance around a
// dataset step's commands: materialize into <root>.partial, then rename onto
// Root once whole, so an interrupted preparation is never mistaken for a
// finished one. The choreography is the executor's, not argv's.
type DatasetSpec struct {
	Name     string `json:"name"`
	Kind     string `json:"kind"`
	Location string `json:"location,omitempty"` // absent for fixture
	Ledgers  *int   `json:"ledgers,omitempty"`  // fixture only
	Root     string `json:"root"`               // the cold pack root this converges on
	Stage    string `json:"stage,omitempty"`    // fixture staging pack dir
	// ConfiguredLocation is the config's location when Location is its
	// rewrite to the plan's pack generation, and absent otherwise.
	ConfiguredLocation string `json:"configured_location,omitempty"`
	// ReadCheck is the one-ledger bench ingest hot that proves the binary
	// reads the dataset before any leg; ReadCheckDir is its scratch dir, which
	// the executor removes before and after it.
	ReadCheck    []string `json:"read_check,omitempty"`
	ReadCheckDir string   `json:"read_check_dir,omitempty"`
}

// Plan is a whole campaign as data: the paths it derives and the steps it
// would execute, in order.
type Plan struct {
	SchemaVersion int         `json:"schema_version"`
	RunID         string      `json:"run_id"` // <name>-<sha8>-<stamp>
	BenchRoot     string      `json:"bench_root"`
	Src           string      `json:"src"`          // <bench_root>/src
	Bin           string      `json:"bin"`          // <bench_root>/bin/stellar-rpc-<sha8>
	BenchCLI      BenchCLI    `json:"bench_cli"`    // bench | legacy: the argv shape of every bench leg
	QueryCLI      QueryCLI    `json:"query_cli"`    // tiered | data-dir: the argv shape of every query leg
	BuildTarget   BuildTarget `json:"build_target"` // the Makefile target the build step runs
	StaticLibs    bool        `json:"static_libs"`  // static RocksDB and zstd, and --enable-rpcv2 on every bench leg
	// RPCV2BuildFlag reports that the build step passes RPCV2=true to make.
	RPCV2BuildFlag bool `json:"rpcv2_build_flag"`
	// PackGeneration is the pack format the built commit reads, and
	// PackMarker the registry markers that chose it; both absent when unknown.
	PackGeneration PackGeneration `json:"pack_generation,omitempty"`
	PackMarker     string         `json:"pack_marker,omitempty"`
	// Profile reports that every timed leg passes --cpuprofile and --memprofile
	// into its --out dir.
	Profile bool `json:"profile"`
	// Storage is the config's [storage] table, each store's parent directory;
	// absent when every leg's dataset is one directory under BenchRoot.
	Storage map[string]string `json:"storage,omitempty"`
	// QueryLedgersLimit is the --ledgers-limit every ledgers query leg passes;
	// absent when the legs pass none.
	QueryLedgersLimit int      `json:"query_ledgers_limit,omitempty"`
	ResultsDir        string   `json:"results_dir"` // <bench_root>/results/<run_id>
	Tarball           string   `json:"tarball"`     // /tmp/bench-results-<run_id>.tgz
	Notes             []string `json:"notes,omitempty"`
	Steps             []Step   `json:"steps"`
}

// Build turns a validated config into the ordered steps a campaign executes.
// It is pure: same cfg, same Inputs, same plan.
func Build(cfg *config.Config, in Inputs) *Plan {
	runID := cfg.Name + "-" + in.Sha8 + "-" + in.Stamp
	p := &Plan{
		SchemaVersion: SchemaVersion,
		RunID:         runID,
		BenchRoot:     in.BenchRoot,
		Src:           filepath.Join(in.BenchRoot, "src"),
		Bin:           filepath.Join(in.BenchRoot, "bin", "stellar-rpc-"+in.Sha8),
		ResultsDir:    filepath.Join(in.BenchRoot, "results", runID),
		Tarball:       "/tmp/bench-results-" + runID + ".tgz",
		BenchCLI:      in.BenchCLI,
	}
	if p.BenchCLI == "" {
		p.BenchCLI = BenchCLIRoot
	}
	p.QueryCLI = in.QueryCLI
	if p.QueryCLI == "" {
		p.QueryCLI = QueryCLITiered
	}
	p.BuildTarget = in.BuildTarget
	if p.BuildTarget == "" {
		p.BuildTarget = BuildRPCV2
	}
	p.StaticLibs = in.StaticLibs
	p.RPCV2BuildFlag = in.RPCV2BuildFlag
	p.PackGeneration = in.PackGeneration
	p.PackMarker = in.PackMarker
	p.Profile = cfg.Profile
	p.Storage = cfg.Storage
	if cfg.Query && p.QueryCLI == QueryCLIDataDir {
		p.QueryLedgersLimit = in.QueryLedgersLimit
	}

	// Both query suites read a database this campaign builds. Query-cold needs
	// the cold store a cold ingest leaves behind, which config validation makes
	// sure of, so every query campaign ingests cold; query-hot needs the hot DB
	// a hot ingest leaves behind, so the hot half is the optional one and only
	// runs when this campaign also ingests hot.
	ingestCold := cfg.Ingest == "cold" || cfg.Ingest == "both"
	ingestHot := cfg.Ingest == "hot" || cfg.Ingest == "both"
	queryCold := cfg.Query
	queryHot := cfg.Query && ingestHot
	if cfg.Query && !ingestHot {
		p.Notes = append(p.Notes, fmt.Sprintf(
			"query = true with ingest = %s leaves no hot DB — running the cold query suite only", cfg.Ingest))
	}
	if cfg.Ingest == "none" && !cfg.Query {
		p.Notes = append(p.Notes, "ingest = none and query = false — this campaign only prepares datasets")
	}

	p.Steps = append(p.Steps, buildStep(p, in))
	for i := range cfg.Datasets {
		p.Steps = append(p.Steps, datasetStep(p, in, &cfg.Datasets[i]))
	}

	// The four suites run in bash's order: all of one before any of the next,
	// so a campaign killed partway through still has whole suites.
	if ingestCold {
		forEachCell(cfg, func(d *config.Dataset, chunk, rep int) {
			p.Steps = append(p.Steps, ingestColdLeg(p, in, cfg, d, chunk, rep))
		})
	}
	if ingestHot {
		forEachCell(cfg, func(d *config.Dataset, chunk, rep int) {
			p.Steps = append(p.Steps, ingestHotLeg(p, in, cfg, d, chunk, rep))
		})
	}
	if queryCold {
		forEachCell(cfg, func(d *config.Dataset, chunk, rep int) {
			for _, qtype := range queryTypes {
				p.Steps = append(p.Steps, queryColdLeg(p, in, cfg, d, chunk, rep, qtype))
			}
			if rep == cfg.Runs {
				p.Steps = append(p.Steps, coldStoreCleanup(p, cfg, d, chunk))
			}
		})
	}
	if queryHot {
		forEachCell(cfg, func(d *config.Dataset, chunk, rep int) {
			for _, qtype := range queryTypes {
				p.Steps = append(p.Steps, queryHotLeg(p, in, cfg, d, chunk, rep, qtype))
			}
		})
	}

	// The tarball needs nothing: it runs even after failed legs, because a
	// campaign that went wrong is precisely the one whose bundle must be
	// preserved for diagnosis.
	p.Steps = append(p.Steps, Step{
		ID:   "tarball",
		Kind: KindTarball,
		Argv: [][]string{{"tar", "-C", filepath.Join(in.BenchRoot, "results"), "-czf", p.Tarball, runID}},
	})
	if cfg.PublishURI != "" {
		p.Steps = append(p.Steps, Step{
			ID:   "publish",
			Kind: KindPublish,
			// A publish step runs no external command, but argv is a required
			// plan.json field: an empty list, never null.
			Argv:       [][]string{},
			Needs:      []string{"tarball"},
			PublishURI: cfg.PublishURI,
		})
	}
	return p
}

// Check reports a config that the commit shape in cannot run. [storage] needs
// a bench that takes --storage-config. When bench ingest cold refuses a
// non-empty --cold-out-dir (stellar-rpc#1070 on), a bsb-s3 dataset can no
// longer backfill several chunks into its one pack root.
func Check(cfg *config.Config, in Inputs) error {
	if cfg.Storage != nil && !in.StorageConfigFlag {
		return fmt.Errorf("[storage] places each store with the bench's --storage-config, which ref '%s' (%s) "+
			"does not have; benchmark a ref that has it, or remove [storage]", cfg.Ref, in.BuiltCommit)
	}
	if !in.EmptyColdOutDir {
		return nil
	}
	for _, d := range cfg.Datasets {
		if d.Kind == config.KindBSBS3 && len(d.Chunks) > 1 {
			return fmt.Errorf("dataset '%s' is bsb-s3 with %d chunks, but at this ref bench ingest cold "+
				"writes one chunk range per empty --cold-out-dir; give it one chunk, or split it into "+
				"one dataset per chunk", d.Name, len(d.Chunks))
		}
	}
	return nil
}

// benchArgv is the head of a bench leg's argv: the binary, then the command
// path of group (ingest or query) and sub in the plan's CLI shape.
func (p *Plan) benchArgv(group string, sub ...string) []string {
	argv := []string{p.Bin}
	if p.StaticLibs {
		argv = append(argv, "--enable-rpcv2")
	}
	if p.BenchCLI == BenchCLILegacy {
		argv = append(argv, "bench-"+group)
	} else {
		argv = append(argv, "bench", group)
	}
	return append(argv, sub...)
}

// goldenOutDir is the --out of the untimed cold backfill that prepares one
// chunk of a bsb-s3 dataset.
func goldenOutDir(p *Plan, d *config.Dataset, chunk int) string {
	return filepath.Join(p.ResultsDir, fmt.Sprintf("golden-%s-c%d", d.Name, chunk))
}

// forEachCell visits every (dataset, chunk, rep) cell in config order — the
// loop nesting every bash suite function shares.
func forEachCell(cfg *config.Config, visit func(d *config.Dataset, chunk, rep int)) {
	for i := range cfg.Datasets {
		d := &cfg.Datasets[i]
		for _, chunk := range d.Chunks {
			for rep := 1; rep <= cfg.Runs; rep++ {
				visit(d, chunk, rep)
			}
		}
	}
}

func buildStep(p *Plan, in Inputs) Step {
	var argv [][]string
	if !p.StaticLibs {
		argv = append(argv, []string{"sh", "-c", fmt.Sprintf(sharedLibsCheck, in.BuiltCommit)})
	}
	argv = append(argv,
		[]string{"git", "-C", p.Src, "-c", "advice.detachedHead=false", "checkout", "-q", "--detach", in.BuiltCommit},
		[]string{"make", "-C", p.Src, "build-libs"},
		// The build goes through the Makefile so the binary carries the
		// repo's GOLDFLAGS (version, commit, branch, build timestamp) that
		// `version` and run.json report. The target writes its binary in
		// the clone root; move it into the versioned path the campaign
		// runs.
		p.makeBuild(),
		[]string{"mv", filepath.Join(p.Src, p.builtBinary()), p.Bin},
	)
	if p.StaticLibs {
		argv = append(argv, []string{"sh", "-c", rpcv2Check, "sh", p.Bin})
	}
	return Step{ID: "build", Kind: KindBuild, Argv: argv}
}

// makeBuild is the make command of the plan's build target.
func (p *Plan) makeBuild() []string {
	argv := []string{"make", "-C", p.Src, string(p.BuildTarget)}
	if p.StaticLibs {
		argv = append(argv, staticLibHomes...)
	}
	if p.RPCV2BuildFlag {
		argv = append(argv, "RPCV2=true")
	}
	return argv
}

// builtBinary is the name of the binary the plan's build target writes.
func (p *Plan) builtBinary() string {
	if p.BuildTarget == BuildStellarRPC {
		return "stellar-rpc"
	}
	return "stellar-rpc-v2"
}

// datasetStep converges one dataset on a local cold pack root, whatever kind it
// is. Only the kinds that invoke the binary under test depend on the build.
func datasetStep(p *Plan, in Inputs, d *config.Dataset) Step {
	root := datasetRoot(in, d)
	step := Step{
		ID:   "dataset-" + d.Name,
		Kind: KindDataset,
		// Starts empty rather than nil so a packs-local dataset, which appends
		// nothing below, still marshals argv as [] — the field is required.
		Argv: [][]string{},
		Dataset: &DatasetSpec{
			Name: d.Name,
			Kind: d.Kind,
			Root: root,
		},
	}
	switch d.Kind {
	case config.KindPacksLocal:
		// Nothing to materialize: the operator already has the pack root, and
		// the executor only validates it.
		step.Dataset.Location = d.Location
	case config.KindPacksGS:
		step.Dataset.Location = d.Location
		// Clear the empty leftover of an earlier cleared-out fetch, or the
		// rename below would nest the partial inside it. The .partial itself is
		// deliberately not listed: rsync resumes into a half-fetched tree.
		step.PreClean = []string{root}
		step.Argv = [][]string{{"gcloud", "storage", "rsync", "-r", d.Location, root + ".partial"}}
	case config.KindPacksS3:
		step.Dataset.Location = DatasetLocation(d, in.PackGeneration)
		if step.Dataset.Location != d.Location {
			step.Dataset.ConfiguredLocation = d.Location
			p.Notes = append(p.Notes, fmt.Sprintf(
				"dataset %s: fetching %s, not the configured %s — stellar-rpc %s reads %s (registry marker %s)",
				d.Name, step.Dataset.Location, d.Location, in.Sha8, in.PackGeneration, in.PackMarker))
		}
		// Same fetch as packs-gs, with the other CLI: `aws s3 sync` copies the
		// prefix's contents into the destination, as gcloud rsync does, and
		// re-copies only what is missing or changed — so the .partial is kept
		// out of pre_clean here too.
		step.PreClean = []string{root}
		step.Argv = [][]string{{"aws", "s3", "sync", step.Dataset.Location, root + ".partial"}}
	case config.KindBSBS3:
		step.Dataset.Location = d.Location
		step.Needs = []string{"build"}
		// Unlike a fetch, a cold backfill cannot resume: restarting on top of a
		// half-written pack tree would double-write it. Each chunk's --out goes
		// too: a resumed campaign re-runs the backfill into the bundle that
		// holds the earlier attempt's out dirs, and the bench CLI refuses a
		// non-empty --out (stellar-rpc#1066).
		step.PreClean = []string{root, root + ".partial"}
		for _, chunk := range d.Chunks {
			step.PreClean = append(step.PreClean, goldenOutDir(p, d, chunk))
		}
		// AWS_EC2_METADATA_DISABLED is set on these commands only: without it
		// the SDK signs requests with the machine's IAM role and the public
		// bucket 403s, but setting it for the whole campaign would also hide
		// those same instance-role credentials from the publish step's `aws
		// s3` calls.
		step.Env = map[string]string{"AWS_EC2_METADATA_DISABLED": "true"}
		for _, chunk := range d.Chunks {
			step.Argv = append(step.Argv, append(p.benchArgv("ingest", "cold"),
				"--source=bsb", "--datastore-type=S3", "--region=us-east-2",
				"--bucket-path="+d.Location,
				"--start-chunk="+strconv.Itoa(chunk), "--num-chunks=1",
				"--cold-out-dir="+root+".partial",
				"--out="+goldenOutDir(p, d, chunk),
			))
		}
	case config.KindFixture:
		stage := filepath.Join(in.BenchRoot, "fixture", d.Name, "ledgers")
		step.Needs = []string{"build"}
		step.Dataset.Stage = stage
		// The staging tree goes too, and by its parent: generation writes the
		// ledgers/ dir itself, so a stale one from a killed run must not survive.
		step.PreClean = []string{filepath.Dir(stage), root, root + ".partial"}
		if d.Ledgers != nil {
			ledgers := *d.Ledgers
			step.Dataset.Ledgers = &ledgers
		}
		for _, chunk := range d.Chunks {
			step.Argv = append(step.Argv, []string{
				p.Bin, "bench-ingest", "fixture",
				"--pack-dir=" + stage, "--chunk=" + strconv.Itoa(chunk),
				"--num-ledgers=" + strconv.Itoa(derefLedgers(d)), "--seed=1",
			})
		}
		// Freezing every chunk after generating every chunk, rather than
		// interleaving, is bash's order: the freeze reads the whole staged
		// pack tree.
		for _, chunk := range d.Chunks {
			step.Argv = append(step.Argv, []string{
				p.Bin, "bench-ingest", "cold",
				"--source=pack", "--pack-dir=" + stage,
				"--start-chunk=" + strconv.Itoa(chunk), "--num-chunks=1",
				"--cold-out-dir=" + root + ".partial",
				"--out=" + filepath.Join(p.ResultsDir, fmt.Sprintf("golden-%s-c%d", d.Name, chunk)),
			})
		}
	}
	readCheck(p, in, d, &step)
	return step
}

func ingestColdLeg(p *Plan, in Inputs, cfg *config.Config, d *config.Dataset, chunk, rep int) Step {
	id := fmt.Sprintf("ingest-cold-%s-c%d-run%d", d.Name, chunk, rep)
	out := filepath.Join(p.ResultsDir, id)
	name := coldName(d, chunk)
	step := Step{
		ID:    id,
		Kind:  KindLeg,
		Timed: true,
		Argv: [][]string{p.legOut(append(p.benchArgv("ingest", "cold"),
			"--source=pack", "--pack-dir="+filepath.Join(datasetRoot(in, d), "ledgers"),
			"--start-chunk="+strconv.Itoa(chunk), "--num-chunks=1",
			"--workers="+strconv.Itoa(cfg.Workers),
			p.datasetFlag("cold-out-dir", name, id),
		), out)},
		OutDir: out,
		// The cold store is wiped before each rep, so every rep is timed
		// against bare ground. Every rep of a cell builds the same chunk, so
		// the store the last rep leaves behind is the whole store — and that
		// is what the cell's cold query suite reads.
		PreClean:      p.datasetDirs(name),
		Needs:         []string{"build", "dataset-" + d.Name},
		StorageConfig: p.storageConfig(name, id),
	}
	// With no query suite nothing reads that store afterwards, so it goes away
	// as soon as the rep is done instead of squatting for the rest of the
	// campaign. When there is one, the cell's cold store cleanup step frees it.
	if !cfg.Query {
		step.PostClean = p.datasetDirs(name)
	}
	return step
}

func ingestHotLeg(p *Plan, in Inputs, cfg *config.Config, d *config.Dataset, chunk, rep int) Step {
	id := fmt.Sprintf("ingest-hot-%s-c%d-run%d", d.Name, chunk, rep)
	out := filepath.Join(p.ResultsDir, id)
	name := hotName(d, chunk)
	argv := append(p.benchArgv("ingest", "hot"),
		"--source=pack", "--pack-dir="+filepath.Join(datasetRoot(in, d), "ledgers"),
		"--start-chunk="+strconv.Itoa(chunk), p.datasetFlag("hot-dir", name, id),
		"--close-interval="+cfg.CloseInterval,
	)
	if cfg.HotNumLedgers > 0 {
		argv = append(argv, "--num-ledgers="+strconv.Itoa(cfg.HotNumLedgers))
	}
	argv = p.legOut(argv, out)
	return Step{
		ID:     id,
		Kind:   KindLeg,
		Timed:  true,
		Argv:   [][]string{argv},
		OutDir: out,
		// The hot DB is wiped before each rep but deliberately kept after the
		// last one: the hot query suite reads what that rep left behind. Every
		// rep of a cell ingests the same chunk, so the DB the last one leaves
		// is the whole DB.
		PreClean:      p.datasetDirs(name),
		Needs:         []string{"build", "dataset-" + d.Name},
		StorageConfig: p.storageConfig(name, id),
	}
}

func queryColdLeg(p *Plan, in Inputs, cfg *config.Config, d *config.Dataset, chunk, rep int, qtype string) Step {
	id := fmt.Sprintf("query-cold-%s-c%d-%s-run%d", d.Name, chunk, qtype, rep)
	out := filepath.Join(p.ResultsDir, id)
	ingest := fmt.Sprintf("ingest-cold-%s-c%d-run%d", d.Name, chunk, cfg.Runs)
	step := Step{
		ID:     id,
		Kind:   KindLeg,
		Timed:  true,
		Argv:   [][]string{queryColdArgv(p, in, d, chunk, qtype, ingest, out)},
		OutDir: out,
		// The dependency is on the *last* cold-ingest rep of this cell, not on
		// this leg's own rep number: each rep wipes and rebuilds the cold
		// store, so only the final rep's success guarantees a whole store to
		// query.
		Needs: []string{"build", "dataset-" + d.Name, ingest},
	}
	return step
}

// coldStoreCleanup frees a cell's cold store once every cold query leg that
// reads it, every type of every rep, has succeeded, so peak disk stays bounded
// to the campaign's cells. A failed leg skips it: the store stays for
// diagnosis and for a --resume, which re-runs the failed leg against it while
// skipping the cold ingest that built it.
func coldStoreCleanup(p *Plan, cfg *config.Config, d *config.Dataset, chunk int) Step {
	step := Step{
		ID:        fmt.Sprintf("cleanup-cold-%s-c%d", d.Name, chunk),
		Kind:      KindCleanup,
		Argv:      [][]string{},
		PostClean: p.datasetDirs(coldName(d, chunk)),
	}
	for rep := 1; rep <= cfg.Runs; rep++ {
		for _, qtype := range queryTypes {
			step.Needs = append(step.Needs, fmt.Sprintf("query-cold-%s-c%d-%s-run%d", d.Name, chunk, qtype, rep))
		}
	}
	return step
}

// queryColdArgv is a cold query leg's command in the plan's query CLI shape.
// Both shapes read the store this campaign's own cold ingest built, not the
// cold tree banked inside the golden dataset: that one was frozen by another
// binary, and the on-disk index format is allowed to change under it. ingest
// is the cold ingest leg that built that store.
func queryColdArgv(p *Plan, in Inputs, d *config.Dataset, chunk int, qtype, ingest, out string) []string {
	name := coldName(d, chunk)
	var argv []string
	if p.QueryCLI == QueryCLIDataDir {
		argv = p.benchArgv("query", p.datasetFlag("data-dir", name, ingest))
	} else {
		argv = p.benchArgv("query", "cold",
			p.datasetFlag("cold-dir", name, ingest), "--start-chunk="+strconv.Itoa(chunk), "--num-chunks=1")
	}
	argv = append(argv,
		"--types="+qtype,
		"--target-rps="+targetRPS(in, d, qtype),
		"--duration="+in.QueryDuration,
	)
	argv = append(argv, p.ledgersLimitArgs(qtype)...)
	// The tiered shape always evicts a cold leg. The data-dir shape evicts by
	// default too; the flag pins that, so a changed default cannot turn a cold
	// leg into a warm one.
	if p.QueryCLI == QueryCLIDataDir {
		argv = append(argv, "--evict-page-cache=true")
	}
	return p.legOut(argv, out)
}

func queryHotLeg(p *Plan, in Inputs, cfg *config.Config, d *config.Dataset, chunk, rep int, qtype string) Step {
	id := fmt.Sprintf("query-hot-%s-c%d-%s-run%d", d.Name, chunk, qtype, rep)
	out := filepath.Join(p.ResultsDir, id)
	name := hotName(d, chunk)
	ingest := fmt.Sprintf("ingest-hot-%s-c%d-run%d", d.Name, chunk, cfg.Runs)
	var argv []string
	if p.QueryCLI == QueryCLIDataDir {
		argv = p.benchArgv("query", p.datasetFlag("data-dir", name, ingest))
	} else {
		argv = p.benchArgv("query", "hot", p.datasetFlag("hot-dir", name, ingest), "--chunk="+strconv.Itoa(chunk))
	}
	argv = append(argv,
		"--types="+qtype,
		"--target-rps="+targetRPS(in, d, qtype),
		"--duration="+in.QueryDuration,
		"--warmup=20",
	)
	argv = append(argv, p.ledgersLimitArgs(qtype)...)
	// A capped hot ingest leaves a truncated DB; keep the tiered query sampler
	// inside what was ingested. A data-dir query reads only the committed
	// ledgers, which already end at the cap.
	if cfg.HotNumLedgers > 0 && p.QueryCLI != QueryCLIDataDir {
		argv = append(argv, "--sample-ledgers="+strconv.Itoa(cfg.HotNumLedgers))
	}
	argv = p.legOut(argv, out)
	return Step{
		ID:     id,
		Kind:   KindLeg,
		Timed:  true,
		Argv:   [][]string{argv},
		OutDir: out,
		// The dependency is on the *last* hot-ingest rep of this cell, not on
		// this leg's own rep number: each rep wipes and rewrites the hot DB,
		// so only the final rep's success guarantees a whole DB to query.
		Needs: []string{"build", "dataset-" + d.Name, ingest},
	}
}

// legOut ends a timed leg's argv: the profile flags when the plan profiles,
// then --out. On the query bench --cpuprofile is a base path, from which it
// writes one cpu.<type>.<rps>rps.pprof per rate; the heap profile is written
// when the run ends.
func (p *Plan) legOut(argv []string, out string) []string {
	if p.Profile {
		argv = append(argv,
			"--cpuprofile="+filepath.Join(out, "cpu.pprof"),
			"--memprofile="+filepath.Join(out, "mem.pprof"))
	}
	return append(argv, "--out="+out)
}

// ledgersLimitArgs is the --ledgers-limit flag of a ledgers query leg, or
// nothing when the plan sets no limit or the leg is another type.
func (p *Plan) ledgersLimitArgs(qtype string) []string {
	if qtype != "ledgers" || p.QueryLedgersLimit == 0 {
		return nil
	}
	return []string{"--ledgers-limit=" + strconv.Itoa(p.QueryLedgersLimit)}
}

// targetRPS renders one cell's ladder as bench-query's --target-rps value: the
// rates in ladder order, comma-separated. The 'f' format with the shortest
// round-tripping precision is what bench-query itself spells its per-rate CSV
// rows with, so the two sides name the same rate the same way.
func targetRPS(in Inputs, d *config.Dataset, qtype string) string {
	rates := in.QueryRates[d.Name][qtype]
	parts := make([]string, len(rates))
	for i, r := range rates {
		parts[i] = strconv.FormatFloat(r, 'f', -1, 64)
	}
	return strings.Join(parts, ",")
}

// DatasetLocation is where a dataset is read from by a commit that reads pack
// generation gen: every path segment of a packs-s3 location that names a
// registered generation is renamed to gen, and any other location is the
// configured one.
func DatasetLocation(d *config.Dataset, gen PackGeneration) string {
	reg := packgen.Default()
	if _, ok := reg.Lookup(string(gen)); d.Kind != config.KindPacksS3 || !ok {
		return d.Location
	}
	segs := strings.Split(d.Location, "/")
	for i, seg := range segs {
		if _, ok := reg.Lookup(seg); ok {
			segs[i] = string(gen)
		}
	}
	return strings.Join(segs, "/")
}

// Sha8 is the short commit the plan's binary is named after.
func (p *Plan) Sha8() string { return strings.TrimPrefix(filepath.Base(p.Bin), "stellar-rpc-") }

// LocationGeneration is the registered generation a location's path names,
// or "" when it names none.
func LocationGeneration(location string) PackGeneration {
	for _, seg := range strings.Split(location, "/") {
		if _, ok := packgen.Default().Lookup(seg); ok {
			return PackGeneration(seg)
		}
	}
	return ""
}

// ReadsForeignPacks reports whether a dataset kind reads packs another binary
// wrote. A backfill or a fixture is written by the binary under test.
func ReadsForeignPacks(kind string) bool {
	switch kind {
	case config.KindPacksLocal, config.KindPacksGS, config.KindPacksS3:
		return true
	}
	return false
}

// readCheck sets the dataset step's one-ledger read check: a bench ingest hot
// of the first ledger of the dataset's first chunk, the read the hot and cold
// legs start with. Only the rpcv2 bench CLI (--enable-rpcv2) gets one.
func readCheck(p *Plan, in Inputs, d *config.Dataset, step *Step) {
	if !p.StaticLibs || p.BenchCLI != BenchCLIRoot || !ReadsForeignPacks(d.Kind) || len(d.Chunks) == 0 {
		return
	}
	dir := filepath.Join(in.BenchRoot, "scratch", "readcheck-"+d.Name)
	step.Dataset.ReadCheckDir = dir
	step.Dataset.ReadCheck = append(p.benchArgv("ingest", "hot"),
		"--source=pack", "--pack-dir="+filepath.Join(step.Dataset.Root, "ledgers"),
		"--start-chunk="+strconv.Itoa(d.Chunks[0]), "--num-ledgers=1", "--close-interval=0",
		"--hot-dir="+filepath.Join(dir, "hot"), "--out="+filepath.Join(dir, "out"))
	if !slices.Contains(step.Needs, "build") {
		step.Needs = append(step.Needs, "build")
	}
}

// RewrittenLocations maps each dataset whose location the plan rewrote to
// the location its step reads.
func (p *Plan) RewrittenLocations() map[string]string {
	out := map[string]string{}
	for _, s := range p.Steps {
		if s.Dataset != nil && s.Dataset.ConfiguredLocation != "" {
			out[s.Dataset.Name] = s.Dataset.Location
		}
	}
	return out
}

// datasetRoot is the local cold pack root a dataset converges on: its own
// location when the operator already has the packs, a campaign-owned golden
// directory when the runner has to materialize them.
func datasetRoot(in Inputs, d *config.Dataset) string {
	if d.Kind == config.KindPacksLocal {
		return d.Location
	}
	return filepath.Join(in.BenchRoot, "golden", d.Name)
}

// hotName names a cell's hot DB, and coldName the cold store its cold ingest
// builds and its cold query legs read: the dataset's path under BENCH_ROOT,
// which with [storage] is its path under each store's parent.
func hotName(dataset *config.Dataset, chunk int) string {
	return filepath.Join("hot", dataset.Name, strconv.Itoa(chunk))
}

func coldName(dataset *config.Dataset, chunk int) string {
	return filepath.Join("scratch", dataset.Name, strconv.Itoa(chunk))
}

// datasetFlag is the flag that gives a bench command the dataset name:
// --<rootFlag>=<BENCH_ROOT>/<name>, or with [storage] --storage-config= the
// file of ingest, the leg that writes the dataset.
func (p *Plan) datasetFlag(rootFlag, name, ingest string) string {
	if p.Storage == nil {
		return "--" + rootFlag + "=" + filepath.Join(p.BenchRoot, name)
	}
	return "--storage-config=" + p.storageConfigPath(ingest)
}

// storageConfigPath is the --storage-config file of ingest leg ingest: beside
// its --out dir, which the bench refuses unless empty.
func (p *Plan) storageConfigPath(ingest string) string {
	return filepath.Join(p.ResultsDir, ingest+".storage.toml")
}

// datasetDirs are the directories that hold the dataset name: name under
// BENCH_ROOT, or with [storage] name under each store's parent.
func (p *Plan) datasetDirs(name string) []string {
	if p.Storage == nil {
		return []string{filepath.Join(p.BenchRoot, name)}
	}
	var dirs []string
	for _, key := range config.StorageKeys {
		if dir := filepath.Join(p.Storage[key], name); !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	return dirs
}

// storageConfig is the --storage-config file ingest leg ingest writes for the
// dataset name: each store in name/<key> under the store's parent, and
// data_path name under the ledgers parent. Nil without [storage].
func (p *Plan) storageConfig(name, ingest string) *StorageConfig {
	if p.Storage == nil {
		return nil
	}
	table := map[string]string{"data_path": filepath.Join(p.Storage["ledgers"], name)}
	for _, key := range config.StorageKeys {
		table[key] = filepath.Join(p.Storage[key], name, key)
	}
	return &StorageConfig{Path: p.storageConfigPath(ingest), Storage: table}
}

// derefLedgers is the fixture ledger count; config validation guarantees
// fixture datasets have one, and 0 means the whole chunk.
func derefLedgers(d *config.Dataset) int {
	if d.Ledgers == nil {
		return 0
	}
	return *d.Ledgers
}

// WriteFile writes the plan as indented JSON with a trailing newline.
func (p *Plan) WriteFile(path string) error {
	b, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o644)
}

// Print writes the plan the way bash's --dry-run did: a header per step and one
// `$ command` line per command, with no quoting or escaping — these lines are
// for reading, not for pasting into a shell.
func (p *Plan) Print(w io.Writer) {
	for _, note := range p.Notes {
		fmt.Fprintf(w, "== note: %s\n", note)
	}
	for _, s := range p.Steps {
		fmt.Fprintf(w, "== %s\n", s.ID)
		if len(s.PreClean) > 0 {
			// One line for the whole list, as the executor's single rm -rf.
			fmt.Fprintf(w, "  $ rm -rf %s\n", strings.Join(s.PreClean, " "))
		}
		if s.StorageConfig != nil {
			fmt.Fprintf(w, "  $ write %s\n", s.StorageConfig.Path)
		}
		// A dataset step's .partial dance belongs to the executor, not to argv,
		// so the argv lines alone would hide the destructive half of what a
		// dataset preparation does. These lines are derived from the same
		// DatasetSpec the executor keys off, so a dry run and campaign.log read
		// identically.
		if s.Dataset != nil && fetches(s.Dataset.Kind) {
			fmt.Fprintf(w, "  $ mkdir -p %s.partial\n", s.Dataset.Root)
		}
		prefix := envPrefix(s.Env)
		for _, argv := range s.Argv {
			fmt.Fprintf(w, "  $ %s%s\n", prefix, strings.Join(argv, " "))
		}
		if s.Dataset != nil && materializes(s.Dataset.Kind) {
			fmt.Fprintf(w, "  $ mv %s.partial %s\n", s.Dataset.Root, s.Dataset.Root)
		}
		if s.Dataset != nil && len(s.Dataset.ReadCheck) > 0 {
			fmt.Fprintf(w, "  $ rm -rf %s\n", s.Dataset.ReadCheckDir)
			fmt.Fprintf(w, "  $ %s\n", strings.Join(s.Dataset.ReadCheck, " "))
			fmt.Fprintf(w, "  $ rm -rf %s\n", s.Dataset.ReadCheckDir)
		}
		if s.Kind == KindPublish {
			fmt.Fprintf(w, "  $ campaign publish %s %s\n", p.ResultsDir, s.PublishURI)
		}
		if s.Kind == KindCleanup {
			fmt.Fprintf(w, "  $ rm -rf %s\n", strings.Join(s.PostClean, " "))
		}
	}
}

// materializes reports whether a dataset kind builds its pack root under
// <root>.partial and renames it into place once whole. packs-local is the one
// kind that does not: the operator already has the packs.
func materializes(kind string) bool {
	switch kind {
	case config.KindPacksGS, config.KindPacksS3, config.KindBSBS3, config.KindFixture:
		return true
	}
	return false
}

// fetches reports whether a dataset kind copies an existing pack tree down from
// object storage. Both fetching CLIs need the destination directory to exist;
// the kinds that write their own pack tree create it themselves.
func fetches(kind string) bool {
	switch kind {
	case config.KindPacksGS, config.KindPacksS3:
		return true
	}
	return false
}

// envPrefix renders a step's extra environment as bash printed it: an `env
// K=V ` prefix on the command line. Keys are sorted so the output is stable.
func envPrefix(env map[string]string) string {
	if len(env) == 0 {
		return ""
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString("env ")
	for _, k := range keys {
		fmt.Fprintf(&b, "%s=%s ", k, env[k])
	}
	return b.String()
}
