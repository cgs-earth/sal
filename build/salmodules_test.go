package build

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/iceberg-go/table"
	"github.com/cgs-earth/sal/pkg"
	"github.com/cgs-earth/sal/salmodule"
	"github.com/stretchr/testify/require"
	rdflibgo "github.com/tggo/goRDFlib"
	"github.com/tggo/goRDFlib/turtle"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

const testModuleNamespace = "salmodule://www.github.com/test/history-getter/"

const testModuleCommitHash = "abc123def456abc123def456abc123def456abc"

// testFileModified is when the fake container reports its files were written.
var testFileModified = time.Date(2026, 9, 10, 14, 26, 5, 0, time.UTC)

const testModuleOntology = `{
	"@context": {
		"schema": "https://schema.org/",
		"owl": "http://www.w3.org/2002/07/owl#",
		"xsd": "http://www.w3.org/2001/XMLSchema#",
		"salmodule": "https://w3id.org/sal/salmodule#"
	},
	"@graph": [
		{"@id": ".", "@type": "owl:Ontology"},
		{"@id": "EducationalHistoryFinder", "@type": "owl:Class", "rdfs:subClassOf": {"@id": "salmodule:Task"}},
		{"@id": "maxRetries", "@type": "owl:DatatypeProperty"},
		{"@id": "school", "@type": "owl:ObjectProperty"},
		{"@id": "NotATask", "@type": "owl:Class"}
	]
}`

// testProject is the shape of a SAL project that references a SAL module, as
// described in examples/usage/geoconnex_salmodule_example.ttl. The instance is
// configured with the module's own properties rather than an embedded JSON-LD
// literal.
const testProject = `
	@base <https://example.test/project/> .
	@prefix history: <salmodule://www.github.com/test/history-getter/> .
	@prefix salmodule: <https://w3id.org/sal/salmodule#> .
	@prefix schema: <https://schema.org/> .
	@prefix xsd: <http://www.w3.org/2001/XMLSchema#> .

	<EducationFinder> a history:EducationalHistoryFinder ;
		a salmodule:Task ;
		schema:name "not a module property" ;
		history:maxRetries "5"^^xsd:integer .
`

// captureWarnings routes slog's default logger into a buffer for the test, so a
// warning can be asserted on.
func captureWarnings(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &buf
}

type testContainerRunner struct {
	ontology  string
	runOutput string
	// runStderr is what the run command's container writes to stderr.
	runStderr string
	runErr    error
	runs      int
	// runEnv is the environment the run command was last invoked with, which is
	// how the task instance reaches the module.
	runEnv []string
	// containerFiles are the files, by absolute path, a task can name for copying.
	containerFiles map[string]string
}

// CopyFile serves the fake container's files.
func (r *testContainerRunner) CopyFile(_ context.Context, path string, w io.Writer) (time.Time, error) {
	content, ok := r.containerFiles[path]
	if !ok {
		return time.Time{}, fmt.Errorf("no such file %s", path)
	}
	_, err := io.WriteString(w, content)
	return testFileModified, err
}

// CopyDirectory serves the fake container's files beneath path as one
// directory copy.
func (r *testContainerRunner) CopyDirectory(_ context.Context, path string, visit salmodule.ContainerEntryVisitor) error {
	var paths []string
	for containerPath := range r.containerFiles {
		if strings.HasPrefix(containerPath, path) {
			paths = append(paths, containerPath)
		}
	}
	if len(paths) == 0 {
		return fmt.Errorf("no such directory %s", path)
	}
	sort.Strings(paths)
	for _, containerPath := range paths {
		if err := visit(strings.TrimPrefix(containerPath, path), false, testFileModified, strings.NewReader(r.containerFiles[containerPath])); err != nil {
			return err
		}
	}
	return nil
}

func (r *testContainerRunner) BuildImage(context.Context, string, string) error { return nil }

func (r *testContainerRunner) ImageExists(context.Context, string) (bool, error) { return false, nil }

func (r *testContainerRunner) RunContainer(ctx context.Context, _ string, env []string, cmd []string, consume salmodule.ContainerOutputConsumer) error {
	switch cmd[len(cmd)-1] {
	case salmodule.OntologyCommand:
		return consume(ctx, salmodule.ContainerOutput{Stdout: strings.NewReader(r.ontology), Stderr: strings.NewReader(""), Files: r})
	case salmodule.RunCommand:
		r.runs++
		r.runEnv = env
		if err := consume(ctx, salmodule.ContainerOutput{Stdout: strings.NewReader(r.runOutput), Stderr: strings.NewReader(r.runStderr), Files: r}); err != nil {
			return err
		}
		return r.runErr
	}
	return fmt.Errorf("unexpected command %v", cmd)
}

func testResolver(runner salmodule.ContainerRunner) *salmodule.Resolver {
	return &salmodule.Resolver{
		Runner: runner,
		Command: func(_ context.Context, _ string, _ string, args ...string) ([]byte, error) {
			if args[0] == "rev-parse" {
				return []byte(testModuleCommitHash), nil
			}
			return nil, os.WriteFile(filepath.Join(args[len(args)-1], "Dockerfile"), []byte("FROM scratch\n"), 0644)
		},
	}
}

func parseTestProject(t *testing.T, content string) *rdflibgo.Graph {
	t.Helper()

	graph := rdflibgo.NewGraph(rdflibgo.WithBase("https://example.test/project/"))
	require.NoError(t, turtle.Parse(context.Background(), graph, bytes.NewReader([]byte(content)), turtle.WithBase("https://example.test/project/")))
	return graph
}

func TestFindSalModuleTasksReadsTaskInstances(t *testing.T) {
	tasks, err := findSalModuleTasks(parseTestProject(t, testProject))

	require.NoError(t, err)
	require.Len(t, tasks, 1)
	require.Equal(t, testModuleNamespace+"EducationalHistoryFinder", tasks[0].classIRI)
	require.Equal(t, "https://www.github.com/test/history-getter.git", tasks[0].ref.CloneURL)
	require.True(t, tasks[0].declaredTask)
}

func TestFindSalModuleTasksIgnoresGraphsWithoutModules(t *testing.T) {
	tasks, err := findSalModuleTasks(parseTestProject(t, `
		@prefix schema: <https://schema.org/> .

		<https://example.test/person/bob> a schema:Person ;
			schema:name "Bob" .
	`))

	require.NoError(t, err)
	require.Empty(t, tasks)
}

func TestMaterializeSalModulesMergesTaskOutput(t *testing.T) {
	graph := parseTestProject(t, testProject)
	runner := &testContainerRunner{
		ontology:  testModuleOntology,
		runOutput: `{"@id":"https://example.test/person/bob","@type":"schema:Person","schema:name":"Bob"}`,
	}

	tasksRun, _, err := MaterializeSalModules(context.Background(), graph, nil, testResolver(runner), t.TempDir())

	require.NoError(t, err)
	require.Equal(t, 1, tasksRun)
	require.Equal(t, 1, runner.runs)
	require.True(t, graphHasTriple(graph, "https://example.test/person/bob", "https://schema.org/name", "Bob"))
}

// TestMaterializeSalModulesReportsTheVocabulariesTheOutputUses checks that
// materialization hands the build the namespaces the tasks' output stated its
// triples in, merged across tasks, so the build can pin them.
func TestMaterializeSalModulesReportsTheVocabulariesTheOutputUses(t *testing.T) {
	graph := parseTestProject(t, testProject)
	runner := &testContainerRunner{
		ontology:  testModuleOntology,
		runOutput: `{"@context":{"dcterms":"http://purl.org/dc/terms/"},"@id":"https://example.test/person/bob","@type":["schema:Person","http://stko-kwg.geog.ucsb.edu/lod/ontology/S2Cell_Level11"],"dcterms:title":"Bob"}`,
	}

	_, vocabularies, err := MaterializeSalModules(context.Background(), graph, nil, testResolver(runner), t.TempDir())

	require.NoError(t, err)
	// dcterms is bound by the node's own @context and schema by the module's;
	// a plain literal's datatype is xsd:string, so xsd is among them like any
	// other datatype's namespace; the class written as a full IRI is parsed
	// but declares no vocabulary, and nothing binds rdf for the @type itself
	require.Equal(t, []string{"http://purl.org/dc/terms/", "http://www.w3.org/2001/XMLSchema#", "https://schema.org/"}, vocabularies)
}

// TestMaterializeSalModulesNamesRelativeOutputUnderTheProject checks that a
// relative IRI a task emits resolves against the project namespace rather than
// the module's, since what a task produces is the project's own instance data.
func TestMaterializeSalModulesNamesRelativeOutputUnderTheProject(t *testing.T) {
	graph := parseTestProject(t, testProject)
	runner := &testContainerRunner{
		ontology:  testModuleOntology,
		runOutput: `{"@id":"person/bob","@type":"schema:Person","schema:name":"Bob"}`,
	}

	_, _, err := MaterializeSalModules(context.Background(), graph, nil, testResolver(runner), t.TempDir())

	require.NoError(t, err)
	require.True(t, graphHasTriple(graph, "https://example.test/project/person/bob", "https://schema.org/name", "Bob"))
	require.False(t, graphHasTriple(graph, testModuleNamespace+"person/bob", "https://schema.org/name", "Bob"))
}

// TestMaterializeSalModulesPassesTheInstanceConfiguredInRDF checks that the task
// instance the module receives is built from the instance's RDF properties, and
// that only the properties the module's own vocabulary defines are passed on.
func TestMaterializeSalModulesPassesTheInstanceConfiguredInRDF(t *testing.T) {
	runner := &testContainerRunner{ontology: testModuleOntology}

	_, _, err := MaterializeSalModules(context.Background(), parseTestProject(t, testProject), nil, testResolver(runner), t.TempDir())

	require.NoError(t, err)
	require.Len(t, runner.runEnv, 1)
	name, instance, found := strings.Cut(runner.runEnv[0], "=")
	require.True(t, found)
	require.Equal(t, salmodule.TaskInstanceEnvVar, name)
	require.JSONEq(t, `{
		"@id": "https://example.test/project/EducationFinder",
		"@type": "EducationalHistoryFinder",
		"maxRetries": {"@value": "5", "@type": "xsd:integer"}
	}`, instance)
}

func TestMaterializeSalModulesSkipsClassesThatAreNotTasks(t *testing.T) {
	graph := parseTestProject(t, `
		@base <https://example.test/project/> .
		@prefix history: <salmodule://www.github.com/test/history-getter/> .

		<SomeReference> a history:NotATask .
	`)
	runner := &testContainerRunner{ontology: testModuleOntology}

	tasksRun, _, err := MaterializeSalModules(context.Background(), graph, nil, testResolver(runner), t.TempDir())

	require.NoError(t, err)
	require.Equal(t, 0, tasksRun)
	require.Equal(t, 0, runner.runs)
}

func TestMaterializeSalModulesFailsWhenTheModuleReportsAnError(t *testing.T) {
	graph := parseTestProject(t, testProject)
	runner := &testContainerRunner{
		ontology:  testModuleOntology,
		runOutput: `{"@type":"salmodule:Error","rdfs:label":"Unreachable","rdfs:comment":"reference feature server is unreachable"}`,
	}

	_, _, err := MaterializeSalModules(context.Background(), graph, nil, testResolver(runner), t.TempDir())

	require.Error(t, err)
	require.Contains(t, err.Error(), "Unreachable: reference feature server is unreachable")
}

func TestMaterializeSalModulesPrefersTheModuleErrorOverTheContainerExitStatus(t *testing.T) {
	graph := parseTestProject(t, testProject)
	// a task reports why it failed on stdout and then exits non-zero
	runner := &testContainerRunner{
		ontology:  testModuleOntology,
		runOutput: `{"@type":"salmodule:Error","rdfs:label":"Unreachable","rdfs:comment":"reference feature server is unreachable"}`,
		runErr:    fmt.Errorf("container exited with status 1"),
	}

	_, _, err := MaterializeSalModules(context.Background(), graph, nil, testResolver(runner), t.TempDir())

	require.Error(t, err)
	require.Contains(t, err.Error(), "reference feature server is unreachable")
}

func TestMaterializeSalModulesReportsContainerFailuresWithoutModuleErrors(t *testing.T) {
	graph := parseTestProject(t, testProject)
	runner := &testContainerRunner{
		ontology: testModuleOntology,
		runErr:   fmt.Errorf("container exited with status 137"),
	}

	_, _, err := MaterializeSalModules(context.Background(), graph, nil, testResolver(runner), t.TempDir())

	require.Error(t, err)
	require.Contains(t, err.Error(), "container exited with status 137")
}

// TestMaterializeSalModulesCopiesTheFilesATaskNames checks that a file a task
// names with a file:/// IRI object is copied into the blob store under its
// digest, that the graph refers to the copy rather than the container path,
// and that the copy's name is recorded.
func TestMaterializeSalModulesCopiesTheFilesATaskNames(t *testing.T) {
	graph := parseTestProject(t, testProject)
	blobDir := filepath.Join(t.TempDir(), "blobs")
	runner := &testContainerRunner{
		ontology:       testModuleOntology,
		runOutput:      `{"@id":"https://example.test/dataset","schema:hasPart":{"@id":"file:///tmp/test.txt"}}`,
		containerFiles: map[string]string{"/tmp/test.txt": "hello\n"},
	}

	tasksRun, _, err := MaterializeSalModules(context.Background(), graph, nil, testResolver(runner), blobDir)

	require.NoError(t, err)
	require.Equal(t, 1, tasksRun)
	digest := sha256.Sum256([]byte("hello\n"))
	copyIRI := "urn:sha256:" + hex.EncodeToString(digest[:])
	require.FileExists(t, filepath.Join(blobDir, hex.EncodeToString(digest[:])))
	require.True(t, graphHasTriple(graph, copyIRI, "http://www.w3.org/2000/01/rdf-schema#label", "file:///tmp/test.txt"))
	require.True(t, graphHasTriple(graph, copyIRI, "http://purl.org/dc/terms/modified", "2026-09-10T14:26:05Z"))
	var partIRIs []string
	pkg.Triples(graph, nil, nil, nil)(func(triple rdflibgo.Triple) bool {
		if triple.Predicate.Value() == "https://schema.org/hasPart" {
			partIRIs = append(partIRIs, triple.Object.String())
		}
		return true
	})
	require.Equal(t, []string{copyIRI}, partIRIs)
}

func TestMaterializeSalModulesFailsWhenANamedFileIsMissingFromTheContainer(t *testing.T) {
	graph := parseTestProject(t, testProject)
	runner := &testContainerRunner{
		ontology:  testModuleOntology,
		runOutput: `{"@id":"https://example.test/dataset","schema:hasPart":{"@id":"file:///tmp/missing.txt"}}`,
	}

	_, _, err := MaterializeSalModules(context.Background(), graph, nil, testResolver(runner), t.TempDir())

	require.Error(t, err)
	require.Contains(t, err.Error(), "no such file /tmp/missing.txt")
}

// tableHasTriple reports whether the triples table of the SAL project the
// test runs in holds a row with the subject, predicate, and literal lexical
// form given, which is where an Iceberg build puts what a module produced,
// since it never holds that in the graph it returns.
func tableHasTriple(t *testing.T, subject, predicate, object string) bool {
	t.Helper()
	tbl, err := pkg.GetSalIcebergTable()
	require.NoError(t, err)
	_, records, err := tbl.Scan(table.WithSelectedFields("subject", "predicate", "object_string", "object_integer")).ToArrowRecords(context.Background())
	require.NoError(t, err)
	found := false
	for rec, err := range records {
		require.NoError(t, err)
		subjects := rec.Column(0).(*array.String)
		predicates := rec.Column(1).(*array.String)
		literals := rec.Column(2).(*array.String)
		integers := rec.Column(3).(*array.Int64)
		for i := 0; i < int(rec.NumRows()); i++ {
			if subjects.Value(i) != subject || predicates.Value(i) != predicate {
				continue
			}
			if (literals.IsValid(i) && literals.Value(i) == object) || (integers.IsValid(i) && fmt.Sprint(integers.Value(i)) == object) {
				found = true
			}
		}
		rec.Release()
	}
	return found
}

func graphHasTriple(graph *rdflibgo.Graph, subject, predicate, object string) bool {
	found := false
	pkg.Triples(graph, nil, nil, nil)(func(triple rdflibgo.Triple) bool {
		if triple.Subject.String() != subject || triple.Predicate.Value() != predicate {
			return true
		}
		if literal, ok := triple.Object.(rdflibgo.Literal); ok && literal.Lexical() == object {
			found = true
		}
		return true
	})
	return found
}

// A directory a task names with a trailing slash is copied whole under the
// digest of its contents, with its files verbatim inside, and recorded in the
// blob store's prov.jsonld under that digest together with the module that
// produced it.
func TestMaterializeSalModulesCopiesADirectoryATaskNames(t *testing.T) {
	graph := parseTestProject(t, testProject)
	blobDir := filepath.Join(t.TempDir(), "blobs")
	runner := &testContainerRunner{
		ontology: testModuleOntology,
		runOutput: `{"@id":"https://example.test/dataset","schema:hasPart":{"@id":"file:///out/catalog/"}}` + "\n" +
			`{"@id":"file:///out/catalog/","schema:name":"a STAC catalog"}`,
		containerFiles: map[string]string{
			"/out/catalog/catalog.json": `{"links":[]}`,
			"/out/catalog/items/a.json": `{"id":"a"}`,
		},
	}

	tasksRun, _, err := MaterializeSalModules(context.Background(), graph, nil, testResolver(runner), blobDir)

	require.NoError(t, err)
	require.Equal(t, 1, tasksRun)
	var copyIRI string
	pkg.Triples(graph, nil, nil, nil)(func(triple rdflibgo.Triple) bool {
		if triple.Predicate.Value() == "https://schema.org/hasPart" {
			copyIRI = triple.Object.String()
		}
		return true
	})
	require.True(t, strings.HasPrefix(copyIRI, "urn:sha256:"), copyIRI)
	digest := strings.TrimPrefix(copyIRI, "urn:sha256:")
	require.FileExists(t, filepath.Join(blobDir, digest, "catalog.json"))
	require.FileExists(t, filepath.Join(blobDir, digest, "items", "a.json"))
	provenance, err := salmodule.LoadProvenance(blobDir)
	require.NoError(t, err)
	require.Equal(t, []string{digest + "/"}, provenance.BlobPaths())
	require.True(t, graphHasTriple(graph, copyIRI, "http://www.w3.org/2000/01/rdf-schema#label", "file:///out/catalog/"))
	require.True(t, graphHasTriple(graph, copyIRI, "http://purl.org/dc/terms/identifier", digest+"/"))
	require.True(t, graphHasTriple(graph, copyIRI, "https://schema.org/name", "a STAC catalog"))
	var source string
	sourcePredicate := rdflibgo.NewURIRefUnsafe("http://purl.org/dc/terms/source")
	pkg.Triples(graph, rdflibgo.NewURIRefUnsafe(copyIRI), &sourcePredicate, nil)(func(triple rdflibgo.Triple) bool {
		source = triple.Object.String()
		return true
	})
	require.Equal(t, strings.TrimSuffix(testModuleNamespace, "/"), source)
}

// A directory an earlier run copied is left where it is, on disk and in
// prov.jsonld, when a run produces something else: the blob store is a log
// the user clears, not something a run tidies.
func TestMaterializeSalModulesLeavesDirectoriesEarlierRunsCopied(t *testing.T) {
	graph := parseTestProject(t, testProject)
	blobDir := filepath.Join(t.TempDir(), "blobs")
	require.NoError(t, os.MkdirAll(filepath.Join(blobDir, "1111"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(blobDir, "1111", "stale.json"), []byte("{}"), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(blobDir, salmodule.ProvFile), []byte(`{"@context": {}, "@graph": [{"@id": "urn:sha256:1111", "rdfs:label": "file:///out/old/", "dcterms:identifier": "1111/", "owl:versionIRI": {"@id": "urn:sha256:1111"}}]}`), 0644))
	runner := &testContainerRunner{
		ontology:       testModuleOntology,
		runOutput:      `{"@id":"https://example.test/dataset","schema:hasPart":{"@id":"file:///out/catalog/"}}`,
		containerFiles: map[string]string{"/out/catalog/catalog.json": `{"links":[]}`},
	}

	tasksRun, _, err := MaterializeSalModules(context.Background(), graph, nil, testResolver(runner), blobDir)

	require.NoError(t, err)
	require.Equal(t, 1, tasksRun)
	require.FileExists(t, filepath.Join(blobDir, "1111", "stale.json"))
	provenance, err := salmodule.LoadProvenance(blobDir)
	require.NoError(t, err)
	require.Len(t, provenance.BlobPaths(), 2)
	require.Contains(t, provenance.BlobPaths(), "1111/")
}

// testShapedModuleOntology is testModuleOntology with a salmodule:stdoutShape
// on the task class: every schema:Person the task emits must have a name.
const testShapedModuleOntology = `{
	"@context": {
		"schema": "https://schema.org/",
		"owl": "http://www.w3.org/2002/07/owl#",
		"rdfs": "http://www.w3.org/2000/01/rdf-schema#",
		"sh": "http://www.w3.org/ns/shacl#",
		"xsd": "http://www.w3.org/2001/XMLSchema#",
		"salmodule": "https://w3id.org/sal/salmodule#"
	},
	"@graph": [
		{"@id": ".", "@type": "owl:Ontology"},
		{
			"@id": "EducationalHistoryFinder",
			"@type": "owl:Class",
			"rdfs:subClassOf": {"@id": "salmodule:Task"},
			"salmodule:stdoutShape": {
				"@type": "sh:NodeShape",
				"sh:targetClass": {"@id": "schema:Person"},
				"sh:property": [{"sh:path": {"@id": "schema:name"}, "sh:minCount": 1, "sh:message": "Every person needs a name"}]
			}
		},
		{"@id": "maxRetries", "@type": "owl:DatatypeProperty"}
	]
}`

// TestMaterializeSalModulesFailsWhenOutputViolatesTheStdoutShape checks that
// the shape a module declares for its task's output is enforced at run time,
// and that the violation is what the user is told rather than anything about
// the container.
// Declaring what a task produces is part of the SAL Module contract, but a
// module that declares no salmodule:stdoutShape is run unchecked with a
// warning rather than refused, since modules predate the shape.
func TestMaterializeSalModulesWarnsWhenTheTaskClassHasNoStdoutShape(t *testing.T) {
	logs := captureWarnings(t)
	graph := parseTestProject(t, testProject)
	runner := &testContainerRunner{
		ontology:  testModuleOntology,
		runOutput: `{"@id":"https://example.test/person/bob","@type":"schema:Person","schema:name":"Bob"}`,
	}

	tasksRun, _, err := MaterializeSalModules(context.Background(), graph, nil, testResolver(runner), t.TempDir())

	require.NoError(t, err)
	require.Equal(t, 1, tasksRun)
	require.Contains(t, logs.String(), testModuleNamespace+"EducationalHistoryFinder declares no salmodule:stdoutShape")
}

func TestMaterializeSalModulesIsQuietWhenTheTaskClassHasAStdoutShape(t *testing.T) {
	logs := captureWarnings(t)
	graph := parseTestProject(t, testProject)
	runner := &testContainerRunner{
		ontology:  testShapedModuleOntology,
		runOutput: `{"@id":"person/alice","@type":"schema:Person","schema:name":"Alice"}` + "\n",
	}

	_, _, err := MaterializeSalModules(context.Background(), graph, nil, testResolver(runner), t.TempDir())

	require.NoError(t, err)
	require.NotContains(t, logs.String(), "stdoutShape")
}

// A project may type an instance salmodule:Task to say it is runnable. The
// NodeProducer, NodeConsumer, and NodeProcessor classes are inferred, not
// asserted, so typing an instance with one still counts but is warned about.
func TestFindSalModuleTasksWarnsWhenAnInstanceIsTypedWithAnInferredClass(t *testing.T) {
	logs := captureWarnings(t)
	graph := parseTestProject(t, strings.Replace(testProject, "a salmodule:Task ;", "a salmodule:NodeProducer ;", 1))

	tasks, err := findSalModuleTasks(graph)

	require.NoError(t, err)
	require.Len(t, tasks, 1)
	require.True(t, tasks[0].declaredTask)
	require.Contains(t, logs.String(), "is typed "+salmodule.Namespace+"NodeProducer")
	require.Contains(t, logs.String(), "type it salmodule:Task")
}

func TestMaterializeSalModulesFailsWhenOutputViolatesTheStdoutShape(t *testing.T) {
	graph := parseTestProject(t, testProject)
	runner := &testContainerRunner{
		ontology: testShapedModuleOntology,
		runOutput: `{"@id":"person/alice","@type":"schema:Person","schema:name":"Alice"}` + "\n" +
			`{"@id":"person/bob","@type":"schema:Person"}` + "\n",
	}

	tasksRun, _, err := MaterializeSalModules(context.Background(), graph, nil, testResolver(runner), t.TempDir())

	var shapeErr salmodule.StreamShapeError
	require.ErrorAs(t, err, &shapeErr)
	require.Equal(t, 2, shapeErr.Line)
	require.ErrorContains(t, err, "Every person needs a name")
	require.ErrorContains(t, err, "https://example.test/project/person/bob")
	require.Equal(t, 0, tasksRun)
}

func TestMaterializeSalModulesMergesOutputThatConformsToTheStdoutShape(t *testing.T) {
	graph := parseTestProject(t, testProject)
	runner := &testContainerRunner{
		ontology:  testShapedModuleOntology,
		runOutput: `{"@id":"person/alice","@type":"schema:Person","schema:name":"Alice"}` + "\n",
	}

	tasksRun, _, err := MaterializeSalModules(context.Background(), graph, nil, testResolver(runner), t.TempDir())

	require.NoError(t, err)
	require.Equal(t, 1, tasksRun)
	require.True(t, graphHasTriple(graph, "https://example.test/project/person/alice", "https://schema.org/name", "Alice"))
}

// The span over every task says up front how many tasks and modules the
// build has ahead of it, which is what the progress pane counts against.
func TestMaterializeSalModulesSpanCountsTheTasksAndModules(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder)))
	t.Cleanup(func() { otel.SetTracerProvider(previous) })
	graph := parseTestProject(t, testProject)
	runner := &testContainerRunner{
		ontology:  testModuleOntology,
		runOutput: `{"@id":"https://example.test/person/bob","@type":"schema:Person","schema:name":"Bob"}`,
	}

	_, _, err := MaterializeSalModules(context.Background(), graph, nil, testResolver(runner), t.TempDir())
	require.NoError(t, err)

	var names []string
	var attrs attribute.Set
	for _, span := range recorder.Ended() {
		names = append(names, span.Name())
		if span.Name() == "build.materialize_modules" {
			attrs = attribute.NewSet(span.Attributes()...)
		}
	}
	require.Contains(t, names, "salmodule.task")
	require.Equal(t, "build.materialize_modules", names[len(names)-1])
	tasks, _ := attrs.Value("sal.module.tasks")
	require.Equal(t, int64(1), tasks.AsInt64())
	modules, _ := attrs.Value("sal.modules")
	require.Equal(t, int64(1), modules.AsInt64())
}

// TestMaterializeSalModulesReportsErrorsATaskWritesToStderr checks that a task
// reporting why it failed as a salmodule:Error on stderr, where the SAL Module
// specification has it report errors, fails the run with that message rather
// than with the container's exit status.
func TestMaterializeSalModulesReportsErrorsATaskWritesToStderr(t *testing.T) {
	graph := parseTestProject(t, testProject)
	runner := &testContainerRunner{
		ontology:  testModuleOntology,
		runStderr: "fetching the reference features\n" + `{"@type":"salmodule:Error","rdfs:label":"Unreachable","rdfs:comment":"reference feature server is unreachable"}` + "\n",
		runErr:    fmt.Errorf("container exited with status 1"),
	}

	tasksRun, _, err := MaterializeSalModules(context.Background(), graph, nil, testResolver(runner), t.TempDir())

	var taskErr salmodule.TaskError
	require.ErrorAs(t, err, &taskErr)
	require.Equal(t, []string{"Unreachable: reference feature server is unreachable"}, taskErr.Messages)
	require.Equal(t, 0, tasksRun)
}

// What a task writes to stderr is its control channel, not data: a node
// there, other than an error, is ignored and never reaches the graph.
func TestMaterializeSalModulesKeepsStderrOutOfTheGraph(t *testing.T) {
	graph := parseTestProject(t, testProject)
	runner := &testContainerRunner{
		ontology:  testModuleOntology,
		runOutput: `{"@id":"https://example.test/person/bob","@type":"schema:Person","schema:name":"Bob"}` + "\n",
		runStderr: "progress 1/1\n" + `{"@id":"https://example.test/person/eve","@type":"schema:Person","schema:name":"Eve"}` + "\n",
	}

	tasksRun, _, err := MaterializeSalModules(context.Background(), graph, nil, testResolver(runner), t.TempDir())

	require.NoError(t, err)
	require.Equal(t, 1, tasksRun)
	require.True(t, graphHasTriple(graph, "https://example.test/person/bob", "https://schema.org/name", "Bob"))
	require.False(t, graphHasTriple(graph, "https://example.test/person/eve", "https://schema.org/name", "Eve"))
}

func TestMaterializeSalModulesFailsWhenStderrViolatesTheStderrShape(t *testing.T) {
	graph := parseTestProject(t, testProject)
	ontology := strings.Replace(testShapedModuleOntology, `"salmodule:stdoutShape": {`, `"salmodule:stderrShape": {
				"@type": "sh:NodeShape",
				"sh:targetClass": {"@id": "salmodule:Error"},
				"sh:property": [{"sh:path": {"@id": "rdfs:label"}, "sh:minCount": 1, "sh:message": "An error needs a label"}]
			},
			"salmodule:stdoutShape": {`, 1)
	runner := &testContainerRunner{
		ontology:  ontology,
		runOutput: `{"@id":"person/alice","@type":"schema:Person","schema:name":"Alice"}` + "\n",
		runStderr: `{"@type":"salmodule:Error","rdfs:comment":"no label here"}` + "\n",
	}

	tasksRun, _, err := MaterializeSalModules(context.Background(), graph, nil, testResolver(runner), t.TempDir())

	var shapeErr salmodule.StreamShapeError
	require.ErrorAs(t, err, &shapeErr)
	require.Equal(t, "stderr", shapeErr.Stream)
	require.ErrorContains(t, err, "An error needs a label")
	require.Equal(t, 0, tasksRun)
}

func TestMaterializeSalModulesFailsWhenTheModuleBindsSalmoduleToAnotherNamespace(t *testing.T) {
	// the module declares its class a subclass of salmodule:Task, but its
	// @context binds salmodule elsewhere, so the build must fail rather than
	// leave the instance alone and commit nothing from the module
	runner := &testContainerRunner{ontology: `{
		"@context": {
			"owl": "http://www.w3.org/2002/07/owl#",
			"salmodule": "https://w3id.org/sal/cgs-earth/sal/ontology/salmodule#"
		},
		"@graph": [
			{"@id": ".", "@type": "owl:Ontology"},
			{"@id": "EducationalHistoryFinder", "@type": "owl:Class", "rdfs:subClassOf": {"@id": "salmodule:Task"}}
		]
	}`}

	_, _, err := MaterializeSalModules(context.Background(), parseTestProject(t, testProject), nil, testResolver(runner), t.TempDir())

	require.Error(t, err)
	require.Contains(t, err.Error(), "binds the salmodule prefix to https://w3id.org/sal/cgs-earth/sal/ontology/salmodule#")
	require.Equal(t, 0, runner.runs)
}

// A task instance whose class declares a stdoutShape and no stdinShape is an
// input port of the data product.
func TestInputPortsListsTasksThatProduceWithoutConsuming(t *testing.T) {
	graph := parseTestProject(t, testProject)
	runner := &testContainerRunner{ontology: testShapedModuleOntology}

	ports, err := InputPorts(context.Background(), graph, testResolver(runner))

	require.NoError(t, err)
	require.Equal(t, []string{"https://example.test/project/EducationFinder"}, ports)
	require.Zero(t, runner.runs)
}

func TestInputPortsLeavesOutTasksWithoutAStdoutShape(t *testing.T) {
	graph := parseTestProject(t, testProject)

	ports, err := InputPorts(context.Background(), graph, testResolver(&testContainerRunner{ontology: testModuleOntology}))

	require.NoError(t, err)
	require.Empty(t, ports)
}

// The project node cannot refer to a blank node, so a task instance named by
// one is not recorded.
func TestInputPortsLeavesOutBlankNodeTasks(t *testing.T) {
	logs := captureWarnings(t)
	graph := parseTestProject(t, strings.Replace(testProject, "<EducationFinder>", "_:finder", 1))

	ports, err := InputPorts(context.Background(), graph, testResolver(&testContainerRunner{ontology: testShapedModuleOntology}))

	require.NoError(t, err)
	require.Empty(t, ports)
	require.Contains(t, logs.String(), "is a blank node")
}
