package build

import (
	"context"
	"fmt"
	"log/slog"
	"slices"

	"github.com/cgs-earth/sal/build/validate"
	"github.com/cgs-earth/sal/importation"
	"github.com/cgs-earth/sal/pkg"
	"github.com/cgs-earth/sal/pkg/telemetry"
	rdflibgo "github.com/tggo/goRDFlib"
	"go.opentelemetry.io/otel/attribute"
)

// projectOntologyContent renders the project ontology node .sal/config.jsonld
// carries as a standalone JSON-LD document, so it can be validated and hashed
// like a source file even though it is a node in a shared file rather than a
// file of its own. It returns nil when the project has not declared an
// ontology yet.
func projectOntologyContent(base string) ([]byte, error) {
	path, err := pkg.SalConfigPath()
	if err != nil {
		return nil, err
	}
	ontology, err := importation.ReadOntology(path, base)
	if err != nil {
		return nil, fmt.Errorf("build: %w", err)
	}
	if ontology == nil {
		return nil, nil
	}
	return importation.SerializeOntology(ontology)
}

// RecordInputPorts makes ports the dprod:inputPort list of the project node,
// both in the graph being built and in .sal/config.jsonld, replacing whatever
// the node listed before. The file is only written when the list changed, so
// a build of an unchanged project leaves the worktree clean. It must run after
// the pins are saved, since PinnedVocabularies.Save writes back the project
// node as it read it.
func RecordInputPorts(graph *rdflibgo.Graph, base string, ports []string) error {
	path, err := pkg.SalConfigPath()
	if err != nil {
		return err
	}
	ontology, err := importation.ReadOntology(path, base)
	if err != nil {
		return fmt.Errorf("build: %w", err)
	}
	if ontology == nil {
		if len(ports) == 0 {
			return nil
		}
		ontology = &importation.Ontology{IRI: base, Base: base}
	}

	subject := rdflibgo.NewURIRefUnsafe(ontology.IRI)
	pkg.RemoveTriples(graph, subject, &importation.DprodInputPort, nil)
	for _, port := range ports {
		pkg.AddTriple(graph, subject, importation.DprodInputPort, rdflibgo.NewURIRefUnsafe(port))
	}

	if slices.Equal(ontology.InputPorts, ports) {
		return nil
	}
	ontology.InputPorts = ports
	if err := importation.WriteOntology(path, ontology); err != nil {
		return fmt.Errorf("build: record input ports: %w", err)
	}
	slog.Info(fmt.Sprintf("Recorded %d dprod:inputPort task instances in %s", len(ports), path))
	return nil
}

// ImportOntologies resolves everything the project's ontology node in
// .sal/config.jsonld lists with owl:imports, at the version the project pins
// for it. An ontology document is merged into the graph being built, so that
// an ontology a project depends on is carried by the data product as the
// project's own statements rather than only referenced from it. That is also
// what makes its class and property hierarchies walkable by a SPARQL property
// path: a query reads only what the table holds, so a vocabulary the project
// pins but does not import contributes no statements. A salmodule:// import
// is such a document too; validate.PinnedGraph obtains it by cloning and building the
// module rather than over HTTP. An OCI artifact is pulled to disk instead and
// kept out of the table entirely. The statements the ontology node makes
// about the project itself arrive separately, validated directly from
// projectOntologyContent rather than through this function.
func ImportOntologies(ctx context.Context, graph *rdflibgo.Graph, pins *validate.PinnedVocabularies) (err error) {
	// one span covers every import, with a build.import_ontology under it per
	// document fetched, so the progress pane has a step to count them against
	ctx, span := telemetry.Start(ctx, "build.import_ontologies")
	defer func() { telemetry.End(span, err) }()
	path, err := pkg.SalConfigPath()
	if err != nil {
		return err
	}
	base, err := pkg.DefaultSalBase()
	if err != nil {
		return err
	}
	importsDir, err := pkg.SalImportsDir()
	if err != nil {
		return err
	}
	pull := func(iri string) error {
		// build has no registry flags, so an artifact behind a private registry
		// is authenticated with the environment the other commands fall back to
		return importation.PullArtifact(ctx, importsDir, iri, importation.ArtifactCredentialsFromEnv())
	}
	fetch := func(iri string) (_ *rdflibgo.Graph, err error) {
		ctx, span := telemetry.Start(ctx, "build.import_ontology", attribute.String("sal.import", iri))
		defer func() { telemetry.End(span, err) }()
		return validate.PinnedGraph(ctx, pins, iri)
	}
	return importOntologies(graph, path, base, fetch, pull)
}

func importOntologies(graph *rdflibgo.Graph, path string, base string, fetch func(string) (*rdflibgo.Graph, error), pull func(string) error) error {
	ontology, err := importation.ReadOntology(path, base)
	if err != nil {
		return fmt.Errorf("build: %w", err)
	}
	if ontology == nil {
		return nil
	}

	for _, iri := range ontology.Imports {
		if importation.IsOciImport(iri) {
			if err := pull(iri); err != nil {
				return fmt.Errorf("build: import %s: %w", iri, err)
			}
			dropImportStatement(graph, iri)
			continue
		}

		imported, err := fetch(iri)
		if err != nil {
			return fmt.Errorf("build: import %s: %w", iri, err)
		}
		mergeGraph(graph, imported)
		slog.Info(fmt.Sprintf("Imported %d triples from %s", graphTripleCount(imported), iri))
	}
	return nil
}

// graphTripleCount counts the statements of a graph.
func graphTripleCount(graph *rdflibgo.Graph) int {
	var count int
	pkg.Triples(graph, nil, nil, nil)(func(rdflibgo.Triple) bool {
		count++
		return true
	})
	return count
}

// dropImportStatement removes the owl:imports statement naming an OCI artifact
// from the graph. The artifact is a file the project pulls rather than an
// ontology it merges, so nothing about it belongs in the triples table; the
// project's ontology node in .sal/config.jsonld stays the record of what was imported.
func dropImportStatement(graph *rdflibgo.Graph, iri string) {
	imports := rdflibgo.NewURIRefUnsafe(owlImportsIRI)
	pkg.RemoveTriples(graph, nil, &imports, rdflibgo.NewURIRefUnsafe(iri))
}

const owlImportsIRI = "http://www.w3.org/2002/07/owl#imports"
