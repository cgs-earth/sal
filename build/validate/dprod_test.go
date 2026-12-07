package validate

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cgs-earth/sal/pkg"
	"github.com/stretchr/testify/require"
	rdflibgo "github.com/tggo/goRDFlib"
)

// testDprodVocabulary stands in for the DPROD ontology document, which names
// its terms under https://ekgf.github.io/dprod/ rather than under either
// namespace projects declare DPROD with.
const testDprodVocabulary = `@base <https://ekgf.github.io/dprod/> .
@prefix dprod: <https://ekgf.github.io/dprod/> .
@prefix dcat: <http://www.w3.org/ns/dcat#> .
@prefix owl: <http://www.w3.org/2002/07/owl#> .
@prefix rdf: <http://www.w3.org/1999/02/22-rdf-syntax-ns#> .
@prefix rdfs: <http://www.w3.org/2000/01/rdf-schema#> .

dprod: a owl:Ontology .
dprod:DataProduct a owl:Class, rdfs:Class ;
  rdfs:isDefinedBy dprod: ;
  rdfs:subClassOf dcat:Resource .
dprod:Enumeration a owl:Class, rdfs:Class .
dprod:DataProductLifecycleStatus a owl:Class, rdfs:Class ;
  rdfs:subClassOf dprod:Enumeration .
dprod:purpose a rdf:Property, owl:DatatypeProperty ;
  rdfs:domain dprod:DataProduct .
`

// dprodPins serves the DPROD stand-in from the document URL both DPROD
// namespaces resolve to, as text/plain the way omg.org serves it, and fails on
// any other fetch.
func dprodPins() *PinnedVocabularies {
	pins := EphemeralVocabularies()
	pins.Fetch = func(_ context.Context, u string) ([]byte, string, PinnedVersion, error) {
		if u == dprodDocumentURL {
			return []byte(testDprodVocabulary), "text/plain; charset=UTF-8", PinnedVersion{}, nil
		}
		return nil, "", PinnedVersion{}, fmt.Errorf("%s should not have been dereferenced", u)
	}
	return pins
}

func TestValidateResolvesTheOMGDprodNamespaceAgainstTheOntologyDocument(t *testing.T) {
	path := writeTurtleTestFile(t, `@prefix dprod: <https://www.omg.org/spec/DPROD/dprod/> .
<https://example.test/product> a dprod:DataProduct ;
  dprod:purpose "to test" .
`)

	_, err := NewValidator(dprodPins(), testBase, nil).ValidateFile(context.Background(), path)

	require.NoError(t, err)
}

func TestValidateResolvesTheEKGFDprodNamespaceAgainstTheOntologyDocument(t *testing.T) {
	path := writeTurtleTestFile(t, `@prefix dprod: <https://ekgf.org/dprod/spec/develop/> .
<https://example.test/product> a dprod:DataProduct ;
  dprod:purpose "to test" .
`)

	_, err := NewValidator(dprodPins(), testBase, nil).ValidateFile(context.Background(), path)

	require.NoError(t, err)
}

func TestValidateRejectsAnUndefinedDprodTerm(t *testing.T) {
	path := writeTurtleTestFile(t, `@prefix dprod: <https://www.omg.org/spec/DPROD/dprod/> .
<https://example.test/product> a dprod:DataProductt .
`)

	_, err := NewValidator(dprodPins(), testBase, nil).ValidateFile(context.Background(), path)

	require.ErrorContains(t, err, "dprod:DataProductt")
}

// An import of a DPROD namespace carries the ontology's statements in that
// namespace, so its hierarchy joins the project's data on the same IRIs.
func TestAnImportedDprodNamespaceIsStatedInTheDeclaredNamespace(t *testing.T) {
	const namespace = "https://www.omg.org/spec/DPROD/dprod/"

	graph, err := PinnedGraph(context.Background(), dprodPins(), namespace)
	require.NoError(t, err)

	subClassOf := rdflibgo.NewURIRefUnsafe("http://www.w3.org/2000/01/rdf-schema#subClassOf")
	require.True(t, pkg.Contains(graph, rdflibgo.NewURIRefUnsafe(namespace+"DataProductLifecycleStatus"), subClassOf, rdflibgo.NewURIRefUnsafe(namespace+"Enumeration")))
	pkg.Triples(graph, nil, nil, nil)(func(triple rdflibgo.Triple) bool {
		for _, term := range []rdflibgo.Term{triple.Subject, triple.Predicate, triple.Object} {
			require.NotContains(t, term.String(), "ekgf.github.io", "every IRI of the document's namespace is renamed")
		}
		return true
	})
	bound := map[string]string{}
	pkg.Namespaces(graph)(func(prefix string, iri rdflibgo.URIRef) bool {
		bound[prefix] = iri.Value()
		return true
	})
	require.Equal(t, namespace, bound["dprod"])
}

func TestBothDprodNamespacesAreSeededFromOneDocument(t *testing.T) {
	var fetched []string
	replaceSeedFetch(t, func(ctx context.Context, u string) ([]byte, string, PinnedVersion, error) {
		if u == dprodDocumentURL {
			fetched = append(fetched, u)
			return []byte(testDprodVocabulary), "text/plain; charset=UTF-8", PinnedVersion{}, nil
		}
		return servesSeedDocument(ctx, u)
	})
	blobDir := t.TempDir()

	seeded, err := SeedVocabularies(context.Background(), blobDir)

	require.NoError(t, err)
	require.Contains(t, seeded, "https://www.omg.org/spec/DPROD/dprod/")
	require.Contains(t, seeded, "https://ekgf.org/dprod/spec/develop/")
	require.FileExists(t, filepath.Join(blobDir, documentDigest([]byte(testDprodVocabulary))))
	seeds, err := os.ReadFile(filepath.Join(blobDir, SeedFile))
	require.NoError(t, err)
	require.Equal(t, 2, strings.Count(string(seeds), documentDigest([]byte(testDprodVocabulary))), "both namespaces name the one stored document")
}
