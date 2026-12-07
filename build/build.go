package build

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/cgs-earth/sal/build/load"
	"github.com/cgs-earth/sal/build/validate"
	"github.com/cgs-earth/sal/construct"
	"github.com/cgs-earth/sal/importation"
	"github.com/cgs-earth/sal/pkg"
	"github.com/cgs-earth/sal/pkg/compactstore"
	"github.com/cgs-earth/sal/pkg/telemetry"
	"github.com/cgs-earth/sal/salmodule"
	rdflibgo "github.com/tggo/goRDFlib"
	"go.opentelemetry.io/otel/attribute"
)

type ValidateCmd struct {
	Paths                           []string `arg:"positional" help:"RDF files to validate"`
	PrefixMaps                      []string `arg:"--prefix-maps" help:"prefix mappings to apply as source target pairs or source=target entries"`
	NoCache                         bool     `arg:"--no-cache" help:"resolve vocab prefixes from their remote sources instead of the versions pinned in .sal/config.jsonld"`
	AllowPrefixesWithoutSlashOrHash bool     `arg:"--allow-prefixes-without-slash-or-hash" help:"include a prefix whose namespace does not end in / or # without asking"`
	SalModule                       bool     `arg:"--salmodule" help:"also check that the project is a valid SAL module: that ontology.jsonld and a Dockerfile exist and that the ontology has the structure the SAL Module specification requires, without building or running anything; implied when both files are in the project root"`
}

// Run validates the RDF sources the way a build does, without committing
// anything, and then, with --salmodule or in a project whose root holds an
// ontology.jsonld and a Dockerfile, checks the project as a SAL module. Both
// sets of problems are reported together, each with its file and line.
func (cfg *ValidateCmd) Run() (*rdflibgo.Graph, error) {
	buildCfg := &BuildCmd{
		Paths:                           cfg.Paths,
		PrefixMaps:                      cfg.PrefixMaps,
		NoCache:                         cfg.NoCache,
		AllowPrefixesWithoutSlashOrHash: cfg.AllowPrefixesWithoutSlashOrHash,
		skipCommit:                      true,
		skipProjectChecks:               true,
	}
	moduleDir := cfg.moduleDir()
	checkModule := cfg.SalModule || salmodule.IsModuleRoot(moduleDir)

	graph, err := buildCfg.Run()
	if !checkModule {
		return graph, err
	}
	var errs validate.MultiError
	if nested, ok := err.(validate.MultiError); ok {
		errs = append(errs, nested...)
	} else if err != nil {
		errs = append(errs, err)
	}

	slog.Info("Checking the SAL module in " + moduleDir + " against the SAL Module specification")
	if problems := salmodule.CheckModule(moduleDir, salmodule.LocalNamespace()); len(problems) > 0 {
		errs = append(errs, problems...)
	} else {
		slog.Info("SAL module is valid: " + filepath.Join(moduleDir, salmodule.OntologyFile) + " follows the SAL Module specification and " + filepath.Join(moduleDir, salmodule.DockerfileName) + " exists")
	}
	if len(errs) > 0 {
		return nil, errs
	}
	return graph, nil
}

// moduleDir is the directory the SAL module checks look in: the one directory
// named on the command line when exactly one is, otherwise the root of the
// SAL project, or the current directory outside one.
func (cfg *ValidateCmd) moduleDir() string {
	if len(cfg.Paths) == 1 {
		if info, err := os.Stat(cfg.Paths[0]); err == nil && info.IsDir() {
			return cfg.Paths[0]
		}
	}
	if projectDir, err := findSALProjectDir(os.UserHomeDir); err == nil {
		return projectDir
	}
	return "."
}

type BuildCmd struct {
	Paths                           []string          `arg:"positional" help:"RDF files to validate"`
	Message                         string            `arg:"--message,-m" help:"what this build changes, recorded in the Iceberg snapshot the way a git commit message is; defaults to the message of the git commit HEAD is at, and is required with uncommitted changes"`
	PrefixMaps                      []string          `arg:"--prefix-maps" help:"prefix mappings to apply as source target pairs or source=target entries"`
	Format                          GraphExportFormat `arg:"--format" help:"output format: nq or iceberg" default:"iceberg"`
	Force                           bool              `arg:"--force" help:"force build even if there are uncommitted changes in the git repository"`
	NoCache                         bool              `arg:"--no-cache" help:"resolve vocab prefixes from their remote sources and re-pin them in .sal/config.jsonld"`
	AllowPrefixesWithoutSlashOrHash bool              `arg:"--allow-prefixes-without-slash-or-hash" help:"include a prefix whose namespace does not end in / or # without asking"`
	WithoutSalModules               bool              `arg:"--without-sal-modules" help:"commit the SAL module task configuration the project declares without running any module task"`
	NoTUI                           bool              `arg:"--no-tui" help:"write the log to stderr as it happens instead of opening the progress and log panes"`

	// skip committing the built data to iceberg
	skipCommit bool

	// skip validating that the command is called from within a valid sal project / git repo
	skipProjectChecks bool

	// fromRunCmd is set by `sal run`, the debugging command that re-runs the
	// project's module tasks on top of an existing build. It names the trace
	// after itself and fails when the project declares no task, since running
	// nothing is the one thing it exists to do.
	fromRunCmd bool
}

var findSALProjectDir = pkg.SALProjectDir

// confirm asks the user a yes/no question on the terminal; tests replace it
var confirm = pkg.Confirm

// ErrPrefixRejected is returned when the user declines to include a prefix
// whose namespace does not end in / or #. The prefix and the files declaring
// it are logged before it is returned.
var ErrPrefixRejected = errors.New("build: refused a prefix whose namespace does not end in / or #; fix the namespace, or pass --allow-prefixes-without-slash-or-hash to include it as written")

// ErrConflictingPrefixes is returned when the source files declare one
// vocabulary under namespaces mixing http and https, or with and without a
// trailing / or #. The conflict itself is logged with every file involved
// before it is returned.
var ErrConflictingPrefixes = errors.New("build: a vocabulary is declared under namespaces that mix http and https or a trailing / or #; declare one namespace everywhere or fold them together with --prefix-maps")

var ErrUncommittedChanges = fmt.Errorf("git repository has uncommitted changes; please commit and finalize changes before creating a new build snapshot")

// ErrMessageRequired is returned by a build or run asked to commit a
// snapshot without a --message when there is no git commit to take one
// from: the worktree has uncommitted changes, which only --force builds, so
// the sources match no commit, or the repository has no commit yet. Every
// snapshot carries a message, the way every git commit carries one, so a
// snapshot is never without a reason; a user who only wants the sources
// checked is pointed at `sal validate`.
var ErrMessageRequired = errors.New("--message is required: the sources match no git commit whose message could describe this build, so describe what it changes yourself, the way a git commit message does, for example `sal build --message \"Add foo\"`. To check the project without committing a snapshot, run `sal validate` instead")

// MissingMessage reports whether the build was given no --message, which
// Run then takes from the git commit HEAD is at.
func (cfg *BuildCmd) MissingMessage() bool {
	return strings.TrimSpace(cfg.Message) == ""
}

// resolveMessage settles the message the snapshot of a build records: the
// --message it was given, else the message of the commit HEAD is at, since
// a build of a clean worktree is a build of that commit. A build of a dirty
// worktree, which only --force allows, matches no commit, and a repository
// without a commit has none to take, so both are refused without a
// --message. The message is written back to cfg.Message so that what the
// snapshot recorded can be read off the command afterwards.
func (cfg *BuildCmd) resolveMessage(hasChanges bool) error {
	if !cfg.MissingMessage() {
		return nil
	}
	if hasChanges {
		return ErrMessageRequired
	}
	message, err := gitCommitMessage()
	if err != nil {
		return fmt.Errorf("%w (%v)", ErrMessageRequired, err)
	}
	if strings.TrimSpace(message) == "" {
		return fmt.Errorf("%w (the commit HEAD is at has an empty message)", ErrMessageRequired)
	}
	cfg.Message = strings.TrimSpace(message)
	slog.Info("No --message given; recording the message of the git commit HEAD is at", "message", cfg.Message)
	return nil
}

// confirmPrefixesWithoutTerminator warns about every declared prefix whose
// namespace ends in neither / nor #, and asks before including each one unless
// the user passed --allow-prefixes-without-slash-or-hash. It runs once every file is parsed and before any
// term is checked, so nothing is fetched for a prefix the user then refuses.
func confirmPrefixesWithoutTerminator(validator *validate.Validator, allow bool) error {
	for _, prefix := range validator.PrefixesWithoutTerminator() {
		question := fmt.Sprintf("Detected prefix <%s> in %s which does not end in a / or #, so its terms will be joined straight onto it. Are you sure you want to include this?", prefix.Namespace, strings.Join(prefix.Paths, ", "))
		if allow {
			slog.Warn(question + " Including it because --allow-prefixes-without-slash-or-hash was passed.")
			continue
		}
		if !confirm(question) {
			slog.Error("Refused prefix whose namespace does not end in / or #", "namespace", prefix.Namespace, "declared_in", prefix.Paths)
			return ErrPrefixRejected
		}
	}
	return nil
}

// Run validates RDF files for terms that are not defined by their vocabularies and returns their merged RDF graph.
func (cfg *BuildCmd) Run() (_ *rdflibgo.Graph, err error) {
	if cfg == nil {
		return nil, fmt.Errorf("build: missing arguments")
	}

	// the whole invocation is one trace, named after the subcommand that made
	// it, with the validation of every source, each module built or run, and
	// the iceberg diff and write as spans under it
	traceName := "sal.build"
	if cfg.skipCommit {
		traceName = "sal.validate"
	} else if cfg.fromRunCmd {
		traceName = "sal.run"
	}
	ctx, span := telemetry.Start(context.Background(), traceName)
	defer func() { telemetry.End(span, err) }()

	// only a build that commits a snapshot needs a message and a clean
	// worktree, so that the snapshot says why it was made and maps to a
	// commit; `sal validate` writes nothing, not even a pin, so it validates
	// the sources as they stand. Both are settled before anything is read or
	// fetched, since they are the cheapest things to be missing.
	if !cfg.skipCommit {
		hasChanges, err := uncommittedChangesInGit()
		if err != nil {
			return nil, err
		}
		if hasChanges && !cfg.Force {
			return nil, ErrUncommittedChanges
		}
		if cfg.Force {
			slog.Warn("Creating build with modified source tree. This should only be done for testing purposes.")
		}
		if err := cfg.resolveMessage(hasChanges); err != nil {
			return nil, err
		}
	}

	if !cfg.skipCommit {
		pkg.LogMemoryBudget()
	}

	pins, err := projectVocabularies(cfg.NoCache)
	if err != nil {
		return nil, err
	}

	// a module pinned in .sal/config.jsonld whose image is still on the docker
	// daemon is reused rather than cloned and built again; --no-cache resolves
	// every module from source, the same way it refetches every vocabulary
	resolver := salmodule.Default()
	if !cfg.NoCache {
		for namespace, commit := range pins.PinnedModuleCommits() {
			resolver.UsePinnedCommit(namespace, commit)
		}
	}

	var paths []string
	if len(cfg.Paths) > 0 {
		paths = cfg.Paths
	} else if !cfg.skipProjectChecks {
		projectDir, err := findSALProjectDir(os.UserHomeDir)
		if err != nil {
			return nil, fmt.Errorf("build: find SAL project directory: %w", err)
		}
		paths = []string{projectDir}
	} else {
		// if we are validating rdf data not in a valid sal project, use the current directory
		// as the default
		paths = []string{"."}
	}

	files, err := pkg.FindRdfDataInPaths(paths)
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("no JSON-LD or TTL files found in %s", strings.Join(paths, ", "))
	}
	span.SetAttributes(attribute.Int("sal.files", len(files)))

	vocabsToReplace, err := parsePrefixMaps(cfg.PrefixMaps)
	if err != nil {
		return nil, err
	}

	var base string
	if !cfg.skipProjectChecks {
		base, err = pkg.DefaultSalBase()
		if err != nil {
			return nil, err
		}
	} else {
		// if we are validating rdf data not in a valid sal project, use an empty base
		// since there is no git repo to check against
		base = ""
	}

	// the project ontology node in .sal/config.jsonld is validated and hashed
	// like any other source file, even though it has no file of its own to
	// pass to FindRdfDataInPaths, which skips .sal entirely
	var ontologyContent []byte
	if !cfg.skipProjectChecks {
		if ontologyContent, err = projectOntologyContent(base); err != nil {
			return nil, err
		}
	}

	// the CONSTRUCT queries in sparql/ decide what a build commits as much as
	// the RDF sources do, so they are found, and refused if sal cannot
	// translate one, before anything is fetched or run, and hashed with the
	// sources
	var constructs []construct.Query
	var projectDir string
	hashed := files
	if !cfg.skipCommit {
		if projectDir, err = findSALProjectDir(os.UserHomeDir); err != nil {
			return nil, fmt.Errorf("build: find SAL project directory: %w", err)
		}
		if constructs, err = construct.FindQueries(projectDir); err != nil {
			return nil, err
		}
		hashed = append([]string{}, files...)
		for _, query := range constructs {
			hashed = append(hashed, query.Path)
		}
	}

	hash, err := pkg.HashFilesAndContent(hashed, ontologyContent)
	if err != nil {
		return nil, err
	}

	// every file is parsed before any term is checked, so that the prefixes
	// they declare can be inspected, and the user asked about the doubtful
	// ones, before a single vocabulary is fetched to resolve a term against
	validator := validate.NewValidator(pins, base, vocabsToReplace)
	var docs []*validate.Document
	var errs validate.MultiError
	for _, file := range files {
		doc, err := validator.ParseFile(file)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		docs = append(docs, doc)
	}
	if ontologyContent != nil {
		configPath, err := pkg.SalConfigPath()
		if err != nil {
			return nil, err
		}
		doc, err := validator.ParseContent(ontologyContent, configPath)
		if err != nil {
			errs = append(errs, err)
		} else {
			docs = append(docs, doc)
		}
	}
	// a vocabulary declared under mixed spellings is one error, logged with
	// every file involved, so the summary error can stay short
	for _, conflict := range validator.ConflictingPrefixes() {
		var mixes []string
		if conflict.MixesSchemes {
			mixes = append(mixes, "http and https")
		}
		if conflict.MixesTerminators {
			mixes = append(mixes, "with and without a trailing / or #")
		}
		attrs := []any{"vocabulary", conflict.Vocabulary, "mixes", strings.Join(mixes, ", ")}
		for _, spelling := range conflict.Spellings {
			attrs = append(attrs, spelling.Namespace, spelling.Paths)
		}
		slog.Error("Vocabulary is declared under mixed namespaces, so its terms would not match across files", attrs...)
		errs = append(errs, ErrConflictingPrefixes)
	}
	// a namespace declared under http when the vocabulary defines its terms
	// only under https names nothing, so it is reported where it is declared
	for _, err := range validator.InsecurePrefixes() {
		errs = append(errs, err)
	}
	if len(errs) > 0 {
		return nil, errs
	}
	if err := confirmPrefixesWithoutTerminator(validator, cfg.AllowPrefixesWithoutSlashOrHash); err != nil {
		return nil, err
	}

	// checking the terms is where every vocabulary is fetched, and where a
	// module a file references is cloned and built, so it is a span of its own
	validateCtx, validateSpan := telemetry.Start(ctx, "build.validate_sources", attribute.Int("sal.documents", len(docs)))
	// the graph a build commits holds everything the sources, the imports, and
	// the module tasks produce, which can run to tens of millions of triples,
	// so it is kept in the compact store rather than goRDFlib's own
	finalGraph := rdflibgo.NewGraph(rdflibgo.WithBase(base), rdflibgo.WithStore(compactstore.New()))
	for _, doc := range docs {
		// TODO do this in parallel.
		graph, err := validator.Validate(validateCtx, doc)
		if err != nil {
			if nested, ok := err.(validate.MultiError); ok {
				errs = append(errs, nested...)
			} else {
				errs = append(errs, err)
			}
			continue
		}
		mergeGraph(finalGraph, graph)
	}
	if len(errs) > 0 {
		telemetry.End(validateSpan, errs)
		return nil, errs
	}
	validatedCount := len(docs)
	// a prefix a file declares is pinned even when no term from it was used, so
	// that what a project resolves against is what it declares
	err = validator.PinDeclaredPrefixes(validateCtx)
	telemetry.End(validateSpan, err)
	if err != nil {
		return nil, err
	}
	if validatedCount == 1 {
		slog.Info("Validated 1 file")
	} else {
		slog.Info("Validated " + fmt.Sprint(validatedCount) + " files")
	}

	if !cfg.skipProjectChecks {
		if err := NewTermsHaveClassDefinitions(finalGraph, base); err != nil {
			return nil, err
		}
	}

	if cfg.skipCommit {
		return finalGraph, nil
	}
	if cfg.Format == GraphExportFormatNQuads {
		slog.Warn("Exporting as NQuads. Note this will create a larger and less efficient file than iceberg")
	}

	if err := ImportOntologies(ctx, finalGraph, pins); err != nil {
		return nil, err
	}

	// an Iceberg build spools what it commits to Parquet as it goes rather
	// than holding it in the graph: what the module tasks produce is written
	// there as it is parsed, and the graph of everything else joins it at the
	// end, so the build's memory is bounded by the sources and not by what the
	// modules produce. N-Quads are serialized from a graph, so that format
	// keeps everything in it.
	var spool *load.Spool
	var sink salmodule.TripleSink
	if cfg.Format == GraphExportFormatIceberg {
		if spool, err = newBuildSpool(); err != nil {
			return nil, err
		}
		defer func() {
			if err := spool.Remove(); err != nil {
				slog.Warn("failed to remove the build's scratch files", "path", spool.Dir(), "error", err)
			}
		}()
		sink = spool.Add
	}

	// a build runs every module task the project declares and commits what
	// the tasks produced in the same snapshot as the sources, so that a build
	// is the one operation that produces a snapshot; --without-sal-modules
	// commits only the task configuration, which is validated against the
	// module's ontology and committed like any other RDF either way
	//
	// the task instances whose module produces data without consuming any are
	// the data product's input ports, recorded on the project node; without
	// the modules, whatever the node already lists is committed as it stands
	var inputPorts []string
	if cfg.WithoutSalModules {
		slog.Warn("Skipping SAL module tasks because --without-sal-modules was passed; their configuration is committed without running anything")
	} else {
		if inputPorts, err = InputPorts(ctx, finalGraph, resolver); err != nil {
			return nil, err
		}
		// a port is stated in DPROD, which a node that never used it has
		// not pinned yet
		if len(inputPorts) > 0 {
			validator.PinMaterializedVocabularies(ctx, []string{importation.DprodNamespace})
		}
		blobDir, err := pkg.SalBlobsDir()
		if err != nil {
			return nil, err
		}
		tasksRun, vocabularies, err := MaterializeSalModules(ctx, finalGraph, sink, resolver, blobDir)
		if err != nil {
			return nil, err
		}
		if tasksRun == 0 && cfg.fromRunCmd {
			return nil, ErrNoModuleTasks
		}
		// the vocabularies the tasks' output is stated in are pinned like the
		// ones the sources declare, since their terms reach the table all the
		// same; what a module's own ontology binds without using is not
		if pinned := validator.PinMaterializedVocabularies(ctx, vocabularies); len(pinned) > 0 {
			slog.Info(fmt.Sprintf("Pinned %d vocabularies used by SAL module output: %s", len(pinned), strings.Join(pinned, ", ")))
		}
	}

	// the pins are written only once the build is known to be committable and
	// every task has run, so that a rejected or failed build does not leave the
	// worktree dirty with a lockfile change the next build would then refuse
	// to run against
	if err := pins.Save(); err != nil {
		return nil, fmt.Errorf("build: record pinned vocabularies: %w", err)
	}
	if !cfg.WithoutSalModules && !cfg.skipProjectChecks {
		if err := RecordInputPorts(finalGraph, base, inputPorts); err != nil {
			return nil, err
		}
	}

	// every vocabulary the project pins becomes provenance in the graph itself,
	// so which exact version a build validated against is queryable alongside
	// the data rather than only recorded in .sal/config.jsonld
	pins.AppendProvenance(finalGraph)

	// every file and directory a module task has ever handed over is described
	// in the blob store's prov.jsonld; carrying its record into the graph the
	// way a pinned vocabulary's is means a table built again from source still
	// describes every copy the blob store holds, not only the ones this run made
	if err := appendBlobProvenance(finalGraph); err != nil {
		return nil, err
	}

	// the graph's blank nodes get their stable labels before it joins the
	// spool, which is also what the CONSTRUCT queries refer to them by;
	// nothing is renamed after this
	load.StabilizeBlankNodes(finalGraph)
	if spool != nil {
		if err := spool.AddGraph(finalGraph); err != nil {
			return nil, fmt.Errorf("build: %w", err)
		}
	}

	// the CONSTRUCT queries run last, over everything the build has gathered,
	// and what they construct joins the build before it is committed, so the
	// sources, the module output, and the constructed triples are one snapshot
	constructed, staged, err := MaterializeConstructs(ctx, finalGraph, spool, projectDir, constructs, cfg.Format)
	if err != nil {
		return nil, err
	}
	// whatever happens to the build from here, the branch it was staged on
	// does not outlive it
	defer func() {
		if err := staged.Discard(ctx); err != nil {
			slog.Warn("failed to remove the staged build", "error", err)
		}
	}()
	if constructed != nil {
		if spool != nil {
			if err := spool.AddGraph(constructed); err != nil {
				return nil, fmt.Errorf("build: %w", err)
			}
		}
		mergeGraph(finalGraph, constructed)
	}

	// every module downloaded so far, both the ones validation dereferenced for
	// their vocabulary and the ones materialization ran, is recorded in the table
	if err := ExportGraph(ctx, finalGraph, spool, cfg.Format, hash, resolver.Downloaded(), staged, strings.TrimSpace(cfg.Message)); err != nil {
		return nil, err
	}

	// the catalog is written last, from the table as it now stands, so that
	// what it records is the snapshot and metadata file this build produced
	if cfg.Format == GraphExportFormatIceberg {
		if err := WriteProjectStacCatalog(base); err != nil {
			return nil, fmt.Errorf("build: write STAC catalog: %w", err)
		}
	}

	return finalGraph, err
}

// newBuildSpool makes the spool an Iceberg build commits from, in the scratch
// directory of the project's data directory, which is on the disk the table
// is and is gitignored with it. Whatever a build that was killed left there
// is removed first, since builds of one project never run at once.
func newBuildSpool() (*load.Spool, error) {
	dataDir, err := pkg.SalDataDir()
	if err != nil {
		return nil, err
	}
	scratch := filepath.Join(dataDir, load.ScratchDir)
	if err := os.RemoveAll(scratch); err != nil {
		return nil, fmt.Errorf("build: remove the scratch files of an earlier build: %w", err)
	}
	return load.NewSpool(scratch)
}

// appendBlobProvenance adds the record of every file and directory a SAL
// module task copied into the project's blob store, as .sal/data/blobs/prov.jsonld holds
// it, to the graph being built. RDF built outside a SAL project has no blob
// store, so there is nothing to describe.
func appendBlobProvenance(graph *rdflibgo.Graph) error {
	blobDir, err := pkg.SalBlobsDir()
	if errors.Is(err, pkg.ErrSalDirNotFound) || errors.Is(err, pkg.ErrCantMakeSalDirInHome) {
		return nil
	}
	if err != nil {
		return err
	}
	provenance, err := salmodule.LoadProvenance(blobDir)
	if err != nil {
		return fmt.Errorf("build: read copied directory provenance: %w", err)
	}
	if described := provenance.AppendProvenance(graph); described > 0 {
		slog.Info(fmt.Sprintf("Recorded %d files copied by SAL modules from %s as provenance", described, filepath.Join(blobDir, salmodule.ProvFile)))
	}
	return nil
}

// projectVocabularies opens the vocabulary versions the SAL project being built
// has pinned. RDF validated outside a SAL project has no project to pin
// anything for, so it resolves its vocabularies without recording them.
var projectVocabularies = func(refresh bool) (*validate.PinnedVocabularies, error) {
	path, err := pkg.SalConfigPath()
	if errors.Is(err, pkg.ErrSalDirNotFound) || errors.Is(err, pkg.ErrCantMakeSalDirInHome) {
		return validate.EphemeralVocabularies(), nil
	}
	if err != nil {
		return nil, err
	}
	blobsDir, err := pkg.SalBlobsDir()
	if err != nil {
		return nil, err
	}

	pins, err := validate.LoadPinnedVocabularies(path, blobsDir)
	if err != nil {
		return nil, fmt.Errorf("build: read pinned vocabularies: %w", err)
	}
	pins.Refresh = refresh
	return pins, nil
}

func parsePrefixMaps(values []string) (map[string]string, error) {
	mappings := map[string]string{}
	for i := 0; i < len(values); i++ {
		value := strings.TrimSpace(values[i])
		if value == "" {
			continue
		}
		if source, target, ok := strings.Cut(value, "="); ok {
			source = strings.TrimSpace(source)
			target = strings.TrimSpace(target)
			if source == "" || target == "" {
				return nil, fmt.Errorf("build: invalid prefix mapping %q", value)
			}
			mappings[source] = target
			continue
		}
		if i+1 >= len(values) {
			return nil, fmt.Errorf("build: prefix mapping %q missing target", value)
		}
		target := strings.TrimSpace(values[i+1])
		if target == "" {
			return nil, fmt.Errorf("build: prefix mapping %q missing target", value)
		}
		mappings[value] = target
		i++
	}
	return mappings, nil
}
