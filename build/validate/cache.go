package validate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/cgs-earth/sal/pkg"
	"github.com/cgs-earth/sal/pkg/telemetry"
	"github.com/cgs-earth/sal/salmodule"
	rdflibgo "github.com/tggo/goRDFlib"
	"github.com/tggo/goRDFlib/jsonld"
	"github.com/tggo/goRDFlib/rdfxml"
	"github.com/tggo/goRDFlib/turtle"
	"go.opentelemetry.io/otel/attribute"
)

// vocabularyCache holds the term sets a run has resolved. The documents those
// terms come from are resolved through the project's pins rather than fetched
// here, so a run validates against the versions the project recorded.
type vocabularyCache struct {
	pins         *PinnedVocabularies
	cache        map[string]Vocabulary
	failures     map[string]error
	replacements map[string]string
	base         string
}

func longestPrefixBase(iri string, ctx RdfContext) (string, string, bool) {
	bestPrefix := ""
	bestBase := ""
	if ctx.Vocab != "" && strings.HasPrefix(iri, ctx.Vocab) {
		bestBase = ctx.Vocab
	}
	for prefix, base := range ctx.Prefixes {
		if strings.HasPrefix(iri, base) && len(base) >= len(bestBase) {
			bestPrefix = prefix
			bestBase = base
		}
	}
	return bestPrefix, bestBase, bestBase != ""
}

func (c *vocabularyCache) isDefined(ctx context.Context, iri string, rdfCtx RdfContext) (bool, error) {
	if c.base != "" && strings.HasPrefix(iri, c.base) {
		return true, nil
	}
	if iriWithoutXsdNamepace, found := strings.CutPrefix(iri, XSDNamespace); found {
		return slices.Contains(XSDDatatypes, iriWithoutXsdNamepace), nil
	}

	_, base, ok := longestPrefixBase(iri, rdfCtx)
	if !ok {
		return true, nil
	}
	// The namespace itself names the vocabulary, not a term of it: it is what
	// owl:imports and rdfs:isDefinedBy point at, and a project that types its
	// node schema:Project and imports <https://schema.org/> would otherwise
	// have its own import statement fail as the undefined term "schema:".
	if iri == base {
		return true, nil
	}
	lookupIRI := replacementVocabularyTerm(iri, base, c.replacements)
	base = replacementVocabularyBase(base, c.replacements)
	vocab, err := c.load(ctx, base)
	if err != nil {
		return false, err
	}
	return vocab.terms[lookupIRI], nil
}

// resolvable reports whether a declared prefix names a vocabulary that has to
// be dereferenced. Terms in the project's own base and the XSD built-in
// datatypes are checked without a vocabulary document, so there is no version
// of them to pin.
func (c *vocabularyCache) resolvable(namespace string) bool {
	if c.base != "" && strings.HasPrefix(namespace, c.base) {
		return false
	}
	return namespace != XSDNamespace
}

func replacementVocabularyBase(base string, replacements map[string]string) string {
	if replacements == nil {
		return base
	}
	if replacement, ok := replacements[base]; ok {
		return replacement
	}
	return base
}

func replacementVocabularyTerm(iri, base string, replacements map[string]string) string {
	if replacements == nil {
		return iri
	}
	replacement, ok := replacements[base]
	if !ok {
		return iri
	}
	return replacement + strings.TrimPrefix(iri, base)
}

// schemaOrgNamespace is the one namespace schema.org defines its terms under.
const schemaOrgNamespace = "https://schema.org/"

// schemaOrgDocumentURL is where the schema.org vocabulary is fetched from. The
// namespace itself answers with an HTML page whatever Accept header is sent, so
// it cannot be dereferenced the way other vocabularies are; the current release
// of the vocabulary is published at this URL instead.
const schemaOrgDocumentURL = "https://schema.org/version/latest/schemaorg-current-https.jsonld"

// aliasedVocabulary is a vocabulary projects declare under a namespace that the
// document defining it does not name its terms with. Document is the URL it is
// fetched from and Namespace the one its terms are written under there.
type aliasedVocabulary struct {
	Document  string
	Namespace string
}

const dprodDocumentURL = "https://www.omg.org/spec/DPROD/dprod-ontology.ttl"

// vocabularyAliases are the declared namespaces whose vocabulary is read from
// a document naming its terms under another namespace. DPROD is published by
// OMG under https://www.omg.org/spec/DPROD/dprod/ and developed by EKGF under
// https://ekgf.org/dprod/spec/develop/, but the one ontology document both
// stand for names its terms under https://ekgf.github.io/dprod/, and neither
// namespace serves RDF itself.
var vocabularyAliases = map[string]aliasedVocabulary{
	"https://www.omg.org/spec/DPROD/dprod/": {Document: dprodDocumentURL, Namespace: "https://ekgf.github.io/dprod/"},
	"https://ekgf.org/dprod/spec/develop/":  {Document: dprodDocumentURL, Namespace: "https://ekgf.github.io/dprod/"},
}

// parseVocabularyDocument parses the document of the vocabulary pinned under id
// like serializeRdfDataAndGetVocab, and for an aliased vocabulary renames every
// IRI in the document's own namespace into id, so that its terms, its
// hierarchy when imported, and its prefix binding are all stated in the
// namespace the project declared.
func parseVocabularyDocument(id string, contentType string, body []byte, base string) (map[string]bool, *rdflibgo.Graph, error) {
	terms, parsed, err := serializeRdfDataAndGetVocab(contentType, body, base)
	alias, ok := vocabularyAliases[id]
	if err != nil || !ok || alias.Namespace == id {
		return terms, parsed, err
	}
	rename := func(iri rdflibgo.URIRef) rdflibgo.URIRef {
		if name, found := strings.CutPrefix(iri.Value(), alias.Namespace); found {
			return rdflibgo.NewURIRefUnsafe(id + name)
		}
		return iri
	}
	graph := rdflibgo.NewGraph(rdflibgo.WithBase(base))
	pkg.Namespaces(parsed)(func(prefix string, namespace rdflibgo.URIRef) bool {
		pkg.Bind(graph, prefix, rename(namespace))
		return true
	})
	pkg.Triples(parsed, nil, nil, nil)(func(triple rdflibgo.Triple) bool {
		subject, object := triple.Subject, triple.Object
		if iri, isIRI := subject.(rdflibgo.URIRef); isIRI {
			subject = rename(iri)
		}
		if iri, isIRI := object.(rdflibgo.URIRef); isIRI {
			object = rename(iri)
		}
		pkg.AddTriple(graph, subject, rename(triple.Predicate), object)
		return true
	})
	return extractVocabularyTermsFromGraph(graph), graph, nil
}

// vocabularyDocumentURL is the URL the document defining a namespace is fetched
// from, for the namespaces that are not served at their own IRI.
func vocabularyDocumentURL(base string) string {
	if base == schemaOrgNamespace {
		return schemaOrgDocumentURL
	}
	if alias, ok := vocabularyAliases[base]; ok {
		return alias.Document
	}
	if before, _, ok := strings.Cut(base, "#"); ok {
		return before
	}
	if strings.Contains(base, "opengis.net") && strings.HasSuffix(base, "/") {
		return strings.TrimSuffix(base, "/")
	}
	return base
}

// load resolves the vocabulary a prefix namespace names. The namespace rather
// than the document URL is the key, since that is what a project pins a version
// against; two namespaces served by one document are only fetched once.
func (c *vocabularyCache) load(ctx context.Context, namespace string) (Vocabulary, error) {
	if vocab, ok := c.cache[namespace]; ok {
		return vocab, nil
	}
	if err, ok := c.failures[namespace]; ok {
		return Vocabulary{}, err
	}

	terms, err := c.loadTerms(ctx, namespace)
	if err != nil {
		c.failures[namespace] = err
		return Vocabulary{}, err
	}
	vocab := Vocabulary{terms: terms}
	c.cache[namespace] = vocab
	return vocab, nil
}

// parseBase returns the base that a fetched vocabulary's relative terms resolve
// against. A SAL module ontology declares its terms relative to the module
// itself rather than to the SAL project being built.
func (c *vocabularyCache) parseBase(base string) string {
	if salmodule.IsModuleIRI(base) {
		return base
	}
	return c.base
}

// loadTerms reads the terms a vocabulary defines out of the version the project
// pins for it, pinning what it fetched when there is no pin yet. A document SAL
// cannot parse is an error either way; a fetched one is unpinned again, since
// it is not a version the project should record.
func (c *vocabularyCache) loadTerms(ctx context.Context, namespace string) (_ map[string]bool, err error) {
	// resolving a vocabulary is a fetch, or for a salmodule:// one a clone and
	// a docker build, so it is a span of its own under the document using it
	ctx, span := telemetry.Start(ctx, "validate.load_vocabulary", attribute.String("sal.vocabulary", namespace))
	defer func() { telemetry.End(span, err) }()
	body, mediaType, pinned, err := c.pins.Document(ctx, namespace, vocabularyDocumentURL(namespace))
	if err != nil {
		return nil, err
	}
	span.SetAttributes(attribute.Bool("sal.vocabulary.pinned", pinned), attribute.Int("sal.vocabulary.bytes", len(body)))
	terms, _, err := parseVocabularyDocument(namespace, mediaType, body, c.parseBase(namespace))
	if err != nil {
		if !pinned {
			c.pins.Unpin(namespace)
		}
		return nil, err
	}
	span.SetAttributes(attribute.Int("sal.vocabulary.terms", len(terms)))
	return terms, nil
}

type rdfFormat string

const (
	rdfXMLFormat rdfFormat = "application/rdf+xml"
	turtleFormat rdfFormat = "text/turtle"
	jsonLDFormat rdfFormat = "application/ld+json"
)

// serializeRdfDataAndGetVocab parses a vocabulary document and returns every
// URI-backed term in the resulting graph.
func serializeRdfDataAndGetVocab(contentType string, body []byte, base string) (map[string]bool, *rdflibgo.Graph, error) {
	parsersToTry := []rdfFormat{}

	mediaType, _, _ := mime.ParseMediaType(contentType)
	switch {
	case mediaType == "application/ld+json" || mediaType == "application/json" || strings.HasSuffix(mediaType, "+json"):
		parsersToTry = append(parsersToTry, jsonLDFormat)
	case mediaType == "text/turtle" || mediaType == "application/n-triples" || mediaType == "application/n-quads":
		parsersToTry = append(parsersToTry, turtleFormat)
	case mediaType == "application/rdf+xml" || strings.HasSuffix(mediaType, "+xml") || strings.Contains(mediaType, "xml"):
		parsersToTry = append(parsersToTry, rdfXMLFormat)
	case looksLikeJSON(body):
		parsersToTry = append(parsersToTry, jsonLDFormat)
	case looksLikeTurtle(body):
		parsersToTry = append(parsersToTry, turtleFormat)
	default:
		parsersToTry = append(parsersToTry, rdfXMLFormat, jsonLDFormat, turtleFormat)
	}

	var errs []string
	for _, parser := range parsersToTry {
		graph, err := parseVocabularyRDF(body, base, parser)
		if err == nil {
			return extractVocabularyTermsFromGraph(graph), graph, nil
		}
		errs = append(errs, fmt.Errorf("failed to parse as %s: %w", parser, err).Error())
	}
	return nil, nil, fmt.Errorf("unsupported vocabulary serialization (%s): %s", contentType, strings.Join(errs, "; "))
}

func parseVocabularyRDF(body []byte, base string, format rdfFormat) (*rdflibgo.Graph, error) {
	g := rdflibgo.NewGraph(rdflibgo.WithBase(base))
	switch format {
	case rdfXMLFormat:
		if err := rdfxml.Parse(context.Background(), g, bytes.NewReader(body), rdfxml.WithBase(base)); err != nil {
			return nil, err
		}
	case turtleFormat:
		if err := turtle.Parse(context.Background(), g, bytes.NewReader(body), turtle.WithBase(base)); err != nil {
			return nil, err
		}
	case jsonLDFormat:
		if err := jsonld.Parse(context.Background(), g, bytes.NewReader(body), jsonld.WithBase(base), jsonld.WithUnboundedLines()); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("unknown RDF format: %s", format)
	}
	return g, nil
}

// extractVocabularyTermsFromGraph collects URI terms that a vocabulary defines
// after it has been parsed into an RDF graph.
func extractVocabularyTermsFromGraph(g *rdflibgo.Graph) map[string]bool {
	terms := map[string]bool{}
	pkg.Namespaces(g)(func(_ string, ns rdflibgo.URIRef) bool {
		if ns.Value() != "" {
			terms[ns.Value()] = true
		}
		return true
	})
	pkg.Triples(g, nil, nil, nil)(func(triple rdflibgo.Triple) bool {
		if subj, ok := triple.Subject.(rdflibgo.URIRef); ok {
			terms[subj.Value()] = true
		}
		terms[triple.Predicate.Value()] = true
		if obj, ok := triple.Object.(rdflibgo.URIRef); ok {
			terms[obj.Value()] = true
		}
		if lit, ok := triple.Object.(rdflibgo.Literal); ok {
			terms[lit.Datatype().Value()] = true
		}
		return true
	})
	return terms
}

// PinnedGraph parses the version a project pins of an ontology document into a
// graph, dereferencing and pinning it when the project has no pin for it yet.
// It is how build merges the ontologies a project's .sal/config.jsonld ontology node imports,
// so that an import is carried at the exact version the project recorded. Terms
// in the document that are written relative resolve against the document's own
// IRI, not against the SAL project being built. A vocabulary namespace is
// dereferenced through the same document URL validation used, so a pin whose
// document is missing on disk is fetched from where it came from.
func PinnedGraph(ctx context.Context, pins *PinnedVocabularies, iri string) (*rdflibgo.Graph, error) {
	body, contentType, _, err := pins.Document(ctx, iri, vocabularyDocumentURL(iri))
	if err != nil {
		return nil, err
	}
	base := iri
	// a module names itself without the trailing slash its vocabulary base
	// carries, so an import written that way still has to parse against the base
	if salmodule.IsModuleIRI(iri) {
		ref, err := salmodule.ParseModuleIRI(iri)
		if err != nil {
			return nil, err
		}
		base = ref.Namespace
	}
	_, graph, err := parseVocabularyDocument(iri, contentType, body, base)
	if err != nil {
		return nil, err
	}
	return graph, nil
}

func fetchVocabularyDocument(ctx context.Context, u string) ([]byte, string, PinnedVersion, error) {
	// a salmodule:// vocabulary is not served over HTTP; it is obtained by
	// building the module's container and asking it for its ontology, and it is
	// pinned by the git commit hash of the module repository rather than by the
	// digest of the ontology document, since code the module runs can change
	// without the ontology itself changing
	if salmodule.IsModuleIRI(u) {
		document, mediaType, commitHash, err := salmodule.FetchOntologyDocument(ctx, u)
		if err != nil {
			return nil, "", PinnedVersion{}, err
		}
		return document, mediaType, PinnedVersion{Scheme: gitCommitVersionScheme, Value: commitHash}, nil
	}

	var lastErr error
	for attempt := 1; attempt <= vocabularyFetchAttempts; attempt++ {
		body, mediaType, retry, err := fetchOnce(ctx, u)
		if err == nil {
			return body, mediaType, PinnedVersion{}, nil
		}
		lastErr = err
		if !retry || attempt == vocabularyFetchAttempts || ctx.Err() != nil {
			break
		}
		wait := vocabularyFetchBackoff << (attempt - 1)
		slog.Warn("fetching a vocabulary failed; trying again", "url", u, "attempt", attempt, "retry_in", wait, "error", err)
		select {
		case <-time.After(wait):
		case <-ctx.Done():
		}
	}
	if isNetworkError(lastErr) {
		return nil, "", PinnedVersion{}, fmt.Errorf("the vocabulary host for %s could not be reached after %d attempts: %w; run `sal init` on a network that can reach it to seed the common vocabularies, or place the document under .sal/data/blobs and pin it in .sal/config.jsonld", u, vocabularyFetchAttempts, lastErr)
	}
	return nil, "", PinnedVersion{}, lastErr
}

// vocabularyFetchAttempts and vocabularyFetchBackoff bound how a vocabulary
// fetch is retried: a connection error, a timeout, or a 5xx or 429 answer is
// tried again after one, then two, then four times the backoff, and any other
// answer is final. Tests zero the backoff.
const vocabularyFetchAttempts = 4

var (
	vocabularyFetchBackoff = time.Second
	vocabularyFetchTimeout = 30 * time.Second
)

// fetchOnce makes one request for a vocabulary document. retry reports
// whether a failure is worth another attempt.
func fetchOnce(ctx context.Context, u string) (body []byte, mediaType string, retry bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, vocabularyFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, http.NoBody)
	if err != nil {
		return nil, "", false, err
	}
	req.Header.Set("Accept", "application/ld+json, application/json;q=0.9, text/turtle;q=0.8, application/rdf+xml;q=0.7, text/plain;q=0.6, */*;q=0.1")

	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, "", true, err
	}
	defer func() { _ = res.Body.Close() }()

	body, err = io.ReadAll(res.Body)
	if err != nil {
		return nil, "", true, err
	}
	if res.StatusCode != http.StatusOK {
		return nil, "", res.StatusCode >= 500 || res.StatusCode == http.StatusTooManyRequests, fmt.Errorf("bad response status code: %d", res.StatusCode)
	}
	return body, res.Header.Get("Content-Type"), false, nil
}

// isNetworkError reports whether err is the transport failing to reach the
// host, rather than the host answering with an error.
func isNetworkError(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) || errors.Is(err, context.DeadlineExceeded)
}

func looksLikeJSON(body []byte) bool {
	for _, b := range body {
		switch b {
		case ' ', '\t', '\n', '\r':
			continue
		case '{', '[':
			return true
		default:
			return false
		}
	}
	return false
}

func looksLikeTurtle(body []byte) bool {
	s := strings.TrimSpace(string(body))
	return strings.HasPrefix(s, "@prefix") || strings.HasPrefix(s, "PREFIX") || strings.HasPrefix(s, "@base") || strings.HasPrefix(s, "BASE ")
}

func looksLikeVocabularyBase(value string) bool {
	return strings.HasSuffix(value, "/") || strings.HasSuffix(value, "#")
}
