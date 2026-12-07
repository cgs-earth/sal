package build

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/cgs-earth/sal/importation"
	"github.com/cgs-earth/sal/pkg"
	"github.com/stretchr/testify/require"
	rdflibgo "github.com/tggo/goRDFlib"
)

const ontologyTestBase = "https://github.com/cgs-earth/sal/"

// writeProjectOntology writes content, a standalone JSON-LD ontology document
// the way importation.SerializeOntology renders one, as the ontology node of
// a fresh .sal/config.jsonld, the shape ReadOntology expects on disk.
func writeProjectOntology(t *testing.T, content string) string {
	t.Helper()
	context, node, err := pkg.SplitJSONLDDocument([]byte(content))
	require.NoError(t, err)
	doc := pkg.ConfigDocument{Context: context, Graph: []json.RawMessage{node}}
	raw, err := json.Marshal(doc)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "config.jsonld")
	require.NoError(t, os.WriteFile(path, raw, 0644))
	return path
}

// failOnPull is the pull for a project whose imports are all ontology documents,
// where reaching a registry at all would be the bug.
func failOnPull(t *testing.T) func(string) error {
	t.Helper()
	return func(iri string) error {
		t.Fatalf("unexpected artifact pull of %s", iri)
		return nil
	}
}

func TestImportOntologiesDoesNothingWithoutAProjectOntology(t *testing.T) {
	graph := rdflibgo.NewGraph(rdflibgo.WithBase(ontologyTestBase))
	path := filepath.Join(t.TempDir(), "config.jsonld")

	fetched := false
	err := importOntologies(graph, path, ontologyTestBase, func(string) (*rdflibgo.Graph, error) {
		fetched = true
		return nil, nil
	}, failOnPull(t))

	require.NoError(t, err)
	require.False(t, fetched)
	require.Equal(t, 0, graphTripleCount(graph))
}

func TestImportOntologiesMergesEveryImport(t *testing.T) {
	path := writeProjectOntology(t, `{
  "@context": {
    "dcterms": "http://purl.org/dc/terms/",
    "owl": "http://www.w3.org/2002/07/owl#"
  },
  "@id": ".",
  "@type": "owl:Ontology",
  "dcterms:title": "My Ontology",
  "owl:imports": [
    { "@id": "https://example.com/onto1" },
    { "@id": "https://example.com/onto2" }
  ]
}`)

	var requested []string
	fetch := func(iri string) (*rdflibgo.Graph, error) {
		requested = append(requested, iri)
		imported := rdflibgo.NewGraph()
		pkg.AddTriple(imported,
			rdflibgo.NewURIRefUnsafe(iri+"#Thing"),
			rdflibgo.RDF.Type,
			rdflibgo.NewURIRefUnsafe("http://www.w3.org/2002/07/owl#Class"),
		)
		return imported, nil
	}

	graph := rdflibgo.NewGraph(rdflibgo.WithBase(ontologyTestBase))
	require.NoError(t, importOntologies(graph, path, ontologyTestBase, fetch, failOnPull(t)))

	require.Equal(t, []string{"https://example.com/onto1", "https://example.com/onto2"}, requested)
	// one statement per import; the project ontology's own statements arrive
	// with it as a source file rather than from here
	require.Equal(t, 2, graphTripleCount(graph))
	require.True(t, pkg.Contains(graph,
		rdflibgo.NewURIRefUnsafe("https://example.com/onto1#Thing"),
		rdflibgo.RDF.Type,
		rdflibgo.NewURIRefUnsafe("http://www.w3.org/2002/07/owl#Class"),
	))
}

func TestProjectOntologyContentReturnsTheOntologyNode(t *testing.T) {
	project := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(project, ".sal"), 0755))
	config := filepath.Join(project, ".sal", "config.jsonld")
	require.NoError(t, os.WriteFile(config, []byte(`{
  "@context": { "dcterms": "http://purl.org/dc/terms/", "owl": "http://www.w3.org/2002/07/owl#" },
  "@graph": [
    { "@id": ".", "@type": "owl:Ontology", "dcterms:title": "My Ontology" }
  ]
}`), 0644))
	t.Chdir(project)

	content, err := projectOntologyContent(ontologyTestBase)

	require.NoError(t, err)
	require.NotNil(t, content)
	var doc map[string]any
	require.NoError(t, json.Unmarshal(content, &doc))
	require.Equal(t, "My Ontology", doc["dcterms:title"])
}

// The node sal init writes is validated like a source file too, declaring
// only the prefixes it uses, so a build pins schema.org and dcterms for it.
func TestProjectOntologyContentRendersTheProjectNodeInitWrites(t *testing.T) {
	project := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(project, ".sal"), 0755))
	config := filepath.Join(project, ".sal", "config.jsonld")
	require.NoError(t, os.WriteFile(config, []byte(`{
  "@context": { "dcterms": "http://purl.org/dc/terms/", "schema": "https://schema.org/" },
  "@graph": [
    { "@id": ".", "@type": "schema:Project", "dcterms:description": "A test project" }
  ]
}`), 0644))
	t.Chdir(project)

	content, err := projectOntologyContent(ontologyTestBase)

	require.NoError(t, err)
	require.JSONEq(t, `{
  "@context": { "dcterms": "http://purl.org/dc/terms/", "schema": "https://schema.org/" },
  "@id": ".",
  "@type": "schema:Project",
  "dcterms:description": "A test project"
}`, string(content))
}

func TestProjectOntologyContentReturnsNilWithoutAnOntologyNode(t *testing.T) {
	project := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(project, ".sal"), 0755))
	t.Chdir(project)

	content, err := projectOntologyContent(ontologyTestBase)

	require.NoError(t, err)
	require.Nil(t, content)
}

func TestImportOntologiesReportsWhichImportCouldNotBeFetched(t *testing.T) {
	path := writeProjectOntology(t, `{
  "@context": { "owl": "http://www.w3.org/2002/07/owl#" },
  "@id": ".",
  "@type": "owl:Ontology",
  "owl:imports": [{ "@id": "https://example.com/missing" }]
}`)

	graph := rdflibgo.NewGraph(rdflibgo.WithBase(ontologyTestBase))
	err := importOntologies(graph, path, ontologyTestBase, func(string) (*rdflibgo.Graph, error) {
		return nil, fmt.Errorf("bad response status code: 404")
	}, failOnPull(t))

	require.ErrorContains(t, err, "import https://example.com/missing")
	require.ErrorContains(t, err, "404")
}

func TestImportOntologiesPullsAnOciArtifactAndKeepsItOutOfTheGraph(t *testing.T) {
	path := writeProjectOntology(t, `{
  "@context": { "owl": "http://www.w3.org/2002/07/owl#" },
  "@id": ".",
  "@type": "owl:Ontology",
  "owl:imports": [
    { "@id": "https://example.com/onto1" },
    { "@id": "oci://ghcr.io/cgs-earth/sal:e57e9af" }
  ]
}`)

	// the ontology file is a build source, so its statements are already in the
	// graph by the time the imports are resolved
	graph := rdflibgo.NewGraph(rdflibgo.WithBase(ontologyTestBase))
	project := rdflibgo.NewURIRefUnsafe(ontologyTestBase)
	imports := rdflibgo.NewURIRefUnsafe("http://www.w3.org/2002/07/owl#imports")
	artifact := rdflibgo.NewURIRefUnsafe("oci://ghcr.io/cgs-earth/sal:e57e9af")
	pkg.AddTriple(graph, project, imports, rdflibgo.NewURIRefUnsafe("https://example.com/onto1"))
	pkg.AddTriple(graph, project, imports, artifact)

	var pulled []string
	fetch := func(iri string) (*rdflibgo.Graph, error) {
		imported := rdflibgo.NewGraph()
		pkg.AddTriple(imported, rdflibgo.NewURIRefUnsafe(iri+"#Thing"), rdflibgo.RDF.Type, rdflibgo.NewURIRefUnsafe("http://www.w3.org/2002/07/owl#Class"))
		return imported, nil
	}
	pull := func(iri string) error {
		pulled = append(pulled, iri)
		return nil
	}

	require.NoError(t, importOntologies(graph, path, ontologyTestBase, fetch, pull))

	require.Equal(t, []string{"oci://ghcr.io/cgs-earth/sal:e57e9af"}, pulled)
	// the artifact reference is gone from the graph, while the ontology import
	// sitting next to it in the same file is untouched and was merged
	require.False(t, pkg.Contains(graph, project, imports, artifact))
	require.True(t, pkg.Contains(graph, project, imports, rdflibgo.NewURIRefUnsafe("https://example.com/onto1")))
	require.True(t, pkg.Contains(graph,
		rdflibgo.NewURIRefUnsafe("https://example.com/onto1#Thing"),
		rdflibgo.RDF.Type,
		rdflibgo.NewURIRefUnsafe("http://www.w3.org/2002/07/owl#Class"),
	))
}

// A module's vocabulary is an ontology document like any other; only where it is
// fetched from differs, so it is merged rather than pulled to disk.
func TestImportOntologiesMergesASalModuleOntology(t *testing.T) {
	path := writeProjectOntology(t, `{
  "@context": { "owl": "http://www.w3.org/2002/07/owl#" },
  "@id": ".",
  "@type": "owl:Ontology",
  "owl:imports": [{ "@id": "salmodule://github.com/adplincinst/sample-salmodule-1" }]
}`)

	var requested []string
	fetch := func(iri string) (*rdflibgo.Graph, error) {
		requested = append(requested, iri)
		imported := rdflibgo.NewGraph()
		pkg.AddTriple(imported,
			rdflibgo.NewURIRefUnsafe(iri+"/EducationalHistoryFinder"),
			rdflibgo.RDF.Type,
			rdflibgo.NewURIRefUnsafe("http://www.w3.org/2002/07/owl#Class"),
		)
		return imported, nil
	}

	graph := rdflibgo.NewGraph(rdflibgo.WithBase(ontologyTestBase))
	require.NoError(t, importOntologies(graph, path, ontologyTestBase, fetch, failOnPull(t)))

	require.Equal(t, []string{"salmodule://github.com/adplincinst/sample-salmodule-1"}, requested)
	require.True(t, pkg.Contains(graph,
		rdflibgo.NewURIRefUnsafe("salmodule://github.com/adplincinst/sample-salmodule-1/EducationalHistoryFinder"),
		rdflibgo.RDF.Type,
		rdflibgo.NewURIRefUnsafe("http://www.w3.org/2002/07/owl#Class"),
	))
}

func TestImportOntologiesReportsWhichArtifactCouldNotBePulled(t *testing.T) {
	path := writeProjectOntology(t, `{
  "@context": { "owl": "http://www.w3.org/2002/07/owl#" },
  "@id": ".",
  "@type": "owl:Ontology",
  "owl:imports": [{ "@id": "oci://ghcr.io/cgs-earth/sal:e57e9af" }]
}`)

	graph := rdflibgo.NewGraph(rdflibgo.WithBase(ontologyTestBase))
	err := importOntologies(graph, path, ontologyTestBase, nil, func(string) error {
		return fmt.Errorf("unauthorized")
	})

	require.ErrorContains(t, err, "import oci://ghcr.io/cgs-earth/sal:e57e9af")
	require.ErrorContains(t, err, "unauthorized")
}

// writeProjectNode writes a .sal/config.jsonld holding only the project node
// sal init writes, and makes the project the working directory.
func writeProjectNode(t *testing.T) string {
	t.Helper()
	project := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(project, ".sal"), 0755))
	config := filepath.Join(project, ".sal", "config.jsonld")
	require.NoError(t, importation.WriteOntology(config, &importation.Ontology{
		IRI: ontologyTestBase, Base: ontologyTestBase, IsProject: true, Description: "A test project",
	}))
	t.Chdir(project)
	return config
}

func TestRecordInputPortsWritesThemToTheConfigAndTheGraph(t *testing.T) {
	config := writeProjectNode(t)
	graph := rdflibgo.NewGraph()
	port := ontologyTestBase + "harvest"

	require.NoError(t, RecordInputPorts(graph, ontologyTestBase, []string{port}))

	ontology, err := importation.ReadOntology(config, ontologyTestBase)
	require.NoError(t, err)
	require.Equal(t, []string{port}, ontology.InputPorts)
	require.Equal(t, "A test project", ontology.Description)
	require.True(t, pkg.Contains(graph, rdflibgo.NewURIRefUnsafe(ontologyTestBase), importation.DprodInputPort, rdflibgo.NewURIRefUnsafe(port)))
}

// A build whose ports have not changed leaves the config byte for byte as it
// was, so the worktree stays clean for the next build.
func TestRecordInputPortsLeavesAnUnchangedConfigAlone(t *testing.T) {
	config := writeProjectNode(t)
	port := ontologyTestBase + "harvest"
	require.NoError(t, RecordInputPorts(rdflibgo.NewGraph(), ontologyTestBase, []string{port}))
	before, err := os.ReadFile(config)
	require.NoError(t, err)
	stat, err := os.Stat(config)
	require.NoError(t, err)

	require.NoError(t, RecordInputPorts(rdflibgo.NewGraph(), ontologyTestBase, []string{port}))

	after, err := os.ReadFile(config)
	require.NoError(t, err)
	require.Equal(t, string(before), string(after))
	restat, err := os.Stat(config)
	require.NoError(t, err)
	require.Equal(t, stat.ModTime(), restat.ModTime())
}

// The ports are what the project declares now: one it no longer declares is
// taken out of the config and out of the graph, which the build read it into
// from the config as a source.
func TestRecordInputPortsReplacesThePortsTheProjectNoLongerHas(t *testing.T) {
	config := writeProjectNode(t)
	old := ontologyTestBase + "old"
	require.NoError(t, RecordInputPorts(rdflibgo.NewGraph(), ontologyTestBase, []string{old}))
	graph := rdflibgo.NewGraph()
	subject := rdflibgo.NewURIRefUnsafe(ontologyTestBase)
	pkg.AddTriple(graph, subject, importation.DprodInputPort, rdflibgo.NewURIRefUnsafe(old))

	require.NoError(t, RecordInputPorts(graph, ontologyTestBase, nil))

	ontology, err := importation.ReadOntology(config, ontologyTestBase)
	require.NoError(t, err)
	require.Empty(t, ontology.InputPorts)
	require.False(t, pkg.Contains(graph, subject, importation.DprodInputPort, rdflibgo.NewURIRefUnsafe(old)))
}
