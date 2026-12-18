package poll

import (
	"errors"
	"strings"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/connector"
)

const rssSample = `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:content="http://purl.org/rss/1.0/modules/content/" xmlns:dc="http://purl.org/dc/elements/1.1/">
  <channel>
    <title>Remilia Feed</title>
    <item>
      <title>Release &amp; Notes</title>
      <link>https://example.com/releases/1</link>
      <guid isPermaLink="false">release-1</guid>
      <description>First summary</description>
      <content:encoded><![CDATA[<p>Full content</p>]]></content:encoded>
      <pubDate>Sat, 19 Dec 2026 10:00:00 GMT</pubDate>
      <dc:creator>alice</dc:creator>
    </item>
    <item>
      <title>No GUID</title>
      <description>link identified</description>
      <link>https://example.com/posts/2</link>
      <pubDate>not-a-date</pubDate>
    </item>
  </channel>
</rss>`

const atomSample = `<?xml version="1.0" encoding="utf-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <title>Atom Feed</title>
  <entry>
    <id>urn:uuid:1234</id>
    <title>Atom Title</title>
    <link rel="alternate" href="https://example.com/atom/1"/>
    <link rel="self" href="https://example.com/atom/self"/>
    <updated>2026-12-19T11:00:00Z</updated>
    <published>2026-12-19T09:30:00Z</published>
    <summary>Atom summary</summary>
    <content>Atom content</content>
    <author><name>bob</name></author>
  </entry>
</feed>`

const rdfSample = `<?xml version="1.0"?>
<rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#" xmlns="http://purl.org/rss/1.0/">
  <channel><title>RDF Feed</title></channel>
  <item><title>RDF Item</title><link>https://example.com/rdf/1</link></item>
</rdf:RDF>`

func TestParseFeedRSS(t *testing.T) {
	result, err := parseFeed([]byte(rssSample))
	if err != nil {
		t.Fatalf("parseFeed: %v", err)
	}
	if result.Title != "Remilia Feed" || len(result.Items) != 2 {
		t.Fatalf("result = %+v", result)
	}
	first := result.Items[0]
	if first.View["title"] != "Release & Notes" || first.View["id"] != "release-1" ||
		first.View["link"] != "https://example.com/releases/1" || first.View["summary"] != "First summary" ||
		first.View["content"] != "<p>Full content</p>" || first.View["author"] != "alice" {
		t.Fatalf("first item view = %+v", first.View)
	}
	if first.PublishedText != "2026-12-19T10:00:00Z" || !strings.HasPrefix(first.DedupID, "sha256:") {
		t.Fatalf("first item meta = %+v", first)
	}
	if first.View["published"] != "2026-12-19T10:00:00Z" {
		t.Fatalf("published view = %v", first.View["published"])
	}
	second := result.Items[1]
	if second.View["id"] != "https://example.com/posts/2" || second.PublishedText != "" {
		t.Fatalf("second item = %+v", second)
	}
}

func TestParseFeedAtomAndRDF(t *testing.T) {
	atom, err := parseFeed([]byte(atomSample))
	if err != nil {
		t.Fatalf("parse atom: %v", err)
	}
	if atom.Title != "Atom Feed" || len(atom.Items) != 1 {
		t.Fatalf("atom = %+v", atom)
	}
	item := atom.Items[0]
	if item.View["id"] != "urn:uuid:1234" || item.View["link"] != "https://example.com/atom/1" ||
		item.View["title"] != "Atom Title" || item.View["summary"] != "Atom summary" ||
		item.View["content"] != "Atom content" || item.View["author"] != "bob" {
		t.Fatalf("atom item = %+v", item.View)
	}
	if item.PublishedText != "2026-12-19T09:30:00Z" {
		t.Fatalf("atom published = %q", item.PublishedText)
	}
	rdf, err := parseFeed([]byte(rdfSample))
	if err != nil {
		t.Fatalf("parse rdf: %v", err)
	}
	if rdf.Title != "RDF Feed" || len(rdf.Items) != 1 || rdf.Items[0].View["title"] != "RDF Item" {
		t.Fatalf("rdf = %+v", rdf)
	}
}

func TestParseFeedFallbackIdentityAndErrors(t *testing.T) {
	withoutID := `<rss><channel><title>T</title><item><title>same</title><description>body</description></item></channel></rss>`
	a, err := parseFeed([]byte(withoutID))
	if err != nil {
		t.Fatalf("parse a: %v", err)
	}
	b, err := parseFeed([]byte(withoutID))
	if err != nil {
		t.Fatalf("parse b: %v", err)
	}
	if a.Items[0].DedupID == "" || a.Items[0].DedupID != b.Items[0].DedupID {
		t.Fatalf("fallback identity not deterministic: %q vs %q", a.Items[0].DedupID, b.Items[0].DedupID)
	}
	if a.Items[0].View["id"] != a.Items[0].DedupID {
		t.Fatalf("display id = %v, want dedup id %q", a.Items[0].View["id"], a.Items[0].DedupID)
	}
	different := strings.Replace(withoutID, "same", "different", 1)
	c, err := parseFeed([]byte(different))
	if err != nil {
		t.Fatalf("parse c: %v", err)
	}
	if c.Items[0].DedupID == a.Items[0].DedupID {
		t.Fatal("different content produced same fallback identity")
	}
	for _, bad := range []string{"", "   ", "<notxml", "<html><body/></html>", "<rss><channel>"} {
		if _, err := parseFeed([]byte(bad)); !errors.Is(err, connector.ErrParse) {
			t.Fatalf("parseFeed(%q) = %v, want ErrParse", bad, err)
		}
	}
}

func FuzzParseFeed(f *testing.F) {
	for _, seed := range []string{rssSample, atomSample, rdfSample, "", "<rss><channel><item><title>x</title></item></channel></rss>", "not xml"} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			return
		}
		result, err := parseFeed(data)
		if err != nil {
			return
		}
		for _, item := range result.Items {
			if item.DedupID == "" {
				t.Fatalf("parsed item has empty dedup id: %+v", item)
			}
		}
	})
}
