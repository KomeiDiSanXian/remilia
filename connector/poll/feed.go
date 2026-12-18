package poll

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"strings"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/connector"
)

type parsedItem struct {
	DedupID       string
	View          map[string]any
	PublishedText string
	PublishedAt   time.Time
}

type feedResult struct {
	Title string
	Items []parsedItem
}

type rssDoc struct {
	Channel rssChannel `xml:"channel"`
}

type rssChannel struct {
	Title string    `xml:"title"`
	Items []rssItem `xml:"item"`
}

type rssItem struct {
	Title       string `xml:"title"`
	Link        string `xml:"link"`
	Description string `xml:"description"`
	GUID        string `xml:"guid"`
	PubDate     string `xml:"pubDate"`
	Author      string `xml:"author"`
	Creator     string `xml:"creator"`
	Encoded     string `xml:"encoded"`
}

type rdfDoc struct {
	Channel rssChannel `xml:"channel"`
	Items   []rssItem  `xml:"item"`
}

type atomDoc struct {
	Title   string      `xml:"title"`
	Entries []atomEntry `xml:"entry"`
}

type atomEntry struct {
	ID        string     `xml:"id"`
	Title     string     `xml:"title"`
	Links     []atomLink `xml:"link"`
	Summary   string     `xml:"summary"`
	Content   string     `xml:"content"`
	Published string     `xml:"published"`
	Updated   string     `xml:"updated"`
	Author    atomAuthor `xml:"author"`
}

type atomAuthor struct {
	Name string `xml:"name"`
}

type atomLink struct {
	Href string `xml:"href,attr"`
	Rel  string `xml:"rel,attr"`
}

// parseFeed 解析 RSS 2.0 / RSS 1.0 (RDF) / Atom 1.0 XML。
//
// 解析只做本地 XML 解码，不访问网络；错误不包含 body 内容。
func parseFeed(data []byte) (feedResult, error) {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" {
		return feedResult{}, connector.ErrParse
	}
	var root struct {
		XMLName xml.Name
	}
	if err := xml.Unmarshal(data, &root); err != nil {
		return feedResult{}, wrapParse(err)
	}
	switch strings.ToLower(root.XMLName.Local) {
	case "rss":
		var doc rssDoc
		if err := xml.Unmarshal(data, &doc); err != nil {
			return feedResult{}, wrapParse(err)
		}
		return convertRSS(doc.Channel.Title, doc.Channel.Items), nil
	case "rdf":
		var doc rdfDoc
		if err := xml.Unmarshal(data, &doc); err != nil {
			return feedResult{}, wrapParse(err)
		}
		title := doc.Channel.Title
		items := append(append([]rssItem(nil), doc.Channel.Items...), doc.Items...)
		return convertRSS(title, items), nil
	case "feed":
		var doc atomDoc
		if err := xml.Unmarshal(data, &doc); err != nil {
			return feedResult{}, wrapParse(err)
		}
		return convertAtom(doc), nil
	default:
		return feedResult{}, connector.ErrParse
	}
}

func wrapParse(err error) error {
	if err == nil {
		return connector.ErrParse
	}
	// encoding/xml 错误只包含语法/行号信息，不包含 feed 正文。
	return &parseError{err: err}
}

type parseError struct{ err error }

func (e *parseError) Error() string { return connector.ErrParse.Error() + ": " + e.err.Error() }
func (e *parseError) Unwrap() error { return connector.ErrParse }

func convertRSS(feedTitle string, items []rssItem) feedResult {
	result := feedResult{Title: strings.TrimSpace(feedTitle)}
	for _, raw := range items {
		title := cleanText(raw.Title)
		link := strings.TrimSpace(raw.Link)
		summary := cleanText(raw.Description)
		content := cleanText(raw.Encoded)
		if content == "" {
			content = summary
		}
		author := strings.TrimSpace(raw.Author)
		if author == "" {
			author = strings.TrimSpace(raw.Creator)
		}
		guid := strings.TrimSpace(raw.GUID)
		publishedRaw := strings.TrimSpace(raw.PubDate)
		published := parseFeedTime(publishedRaw)
		result.Items = append(result.Items, buildItem(itemFields{
			ID:           guid,
			Link:         link,
			Title:        title,
			Summary:      summary,
			Content:      content,
			Author:       author,
			PublishedRaw: publishedRaw,
			Published:    published,
			UpdatedRaw:   "",
			FeedTitle:    result.Title,
		}))
	}
	return result
}

func convertAtom(doc atomDoc) feedResult {
	result := feedResult{Title: cleanText(doc.Title)}
	for _, raw := range doc.Entries {
		link := ""
		for _, candidate := range raw.Links {
			href := strings.TrimSpace(candidate.Href)
			if href == "" {
				continue
			}
			rel := strings.ToLower(strings.TrimSpace(candidate.Rel))
			if rel == "" || rel == "alternate" {
				link = href
				break
			}
			if link == "" {
				link = href
			}
		}
		publishedRaw := strings.TrimSpace(raw.Published)
		if publishedRaw == "" {
			publishedRaw = strings.TrimSpace(raw.Updated)
		}
		published := parseFeedTime(publishedRaw)
		result.Items = append(result.Items, buildItem(itemFields{
			ID:           strings.TrimSpace(raw.ID),
			Link:         link,
			Title:        cleanText(raw.Title),
			Summary:      cleanText(raw.Summary),
			Content:      cleanText(raw.Content),
			Author:       strings.TrimSpace(raw.Author.Name),
			PublishedRaw: publishedRaw,
			Published:    published,
			UpdatedRaw:   strings.TrimSpace(raw.Updated),
			FeedTitle:    result.Title,
		}))
	}
	return result
}

type itemFields struct {
	ID           string
	Link         string
	Title        string
	Summary      string
	Content      string
	Author       string
	PublishedRaw string
	Published    time.Time
	UpdatedRaw   string
	FeedTitle    string
}

func buildItem(f itemFields) parsedItem {
	identityToken := ""
	displayID := f.ID
	if displayID == "" {
		displayID = f.Link
	}
	switch {
	case f.ID != "":
		identityToken = "id:" + f.ID
	case f.Link != "":
		identityToken = "link:" + f.Link
	default:
		identityToken = "content:" + f.Title + "\x00" + f.PublishedRaw + "\x00" + f.Summary + "\x00" + f.Content
	}
	sum := sha256.Sum256([]byte(identityToken))
	dedupID := "sha256:" + hex.EncodeToString(sum[:])
	if displayID == "" {
		displayID = dedupID
	}
	publishedText := ""
	if !f.Published.IsZero() {
		publishedText = f.Published.UTC().Format(time.RFC3339Nano)
	}
	view := map[string]any{
		"id":            displayID,
		"dedup_id":      dedupID,
		"title":         f.Title,
		"link":          f.Link,
		"summary":       f.Summary,
		"content":       f.Content,
		"author":        f.Author,
		"published":     publishedText,
		"updated":       f.UpdatedRaw,
		"feed_title":    f.FeedTitle,
		"raw_id":        f.ID,
		"published_raw": f.PublishedRaw,
	}
	if !f.Published.IsZero() {
		view["published_at"] = f.Published.UTC()
	}
	return parsedItem{
		DedupID:       dedupID,
		View:          view,
		PublishedText: publishedText,
		PublishedAt:   f.Published,
	}
}

func cleanText(s string) string {
	return strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n"))
}

func parseFeedTime(raw string) time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		time.RFC1123Z,
		time.RFC1123,
		time.RFC822Z,
		time.RFC822,
		time.RFC850,
		"Mon, 2 Jan 2006 15:04:05 MST",
		"2006-01-02 15:04:05",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}
