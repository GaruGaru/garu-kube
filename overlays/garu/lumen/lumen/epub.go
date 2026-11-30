// EPUB generation for extracted articles, using github.com/go-shiori/go-epub.
//
// Produces an EPUB 3 file containing:
//   - a cover (first article image, shared with the content — no duplicate;
//     or a generated title placeholder when the page has no images)
//   - the Readability article content as XHTML, with images embedded
//   - metadata (title, author, language, identifier, description)
//   - auto-generated table of contents (NCX + NAV)
//
// go-epub writes a spec-compliant OCF container (mimetype first & stored,
// proper namespaces, dcterms:modified), so no post-processing is required.
package main

import (
	"bytes"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"strings"
	"time"
	"unicode"

	"github.com/go-shiori/go-epub"
	"golang.org/x/image/draw"
	"golang.org/x/image/font"
	"golang.org/x/image/font/basicfont"
	"golang.org/x/image/math/fixed"
	"golang.org/x/net/html"
)

// buildEpub renders an extracted Article into an EPUB file and returns the
// raw file bytes. It expects a.Images[].DataURL to be populated (extract
// always embeds images as base64 data URLs).
func buildEpub(a *Article) ([]byte, error) {
	e, err := epub.NewEpub(titleOr(a.Title, "Untitled"))
	if err != nil {
		return nil, fmt.Errorf("create epub: %w", err)
	}
	if byline := cleanByline(a.Byline); byline != "" {
		e.SetAuthor(byline)
	}
	if lang := a.Lang; lang != "" {
		e.SetLang(lang)
	}
	e.SetIdentifier(epubID(a.URL))
	if a.Excerpt != "" {
		e.SetDescription(a.Excerpt)
	}

	// Embed article images. AddImage accepts data URLs directly and returns
	// the internal path to reference in the section XHTML. The first image
	// doubles as the cover (same resource, no extra copy).
	internalByURL := make(map[string]string)
	var coverPath string
	for i, img := range a.Images {
		if len(internalByURL) >= maxImages || img.DataURL == "" {
			continue
		}
		if _, ok := internalByURL[img.URL]; ok {
			continue // already embedded
		}
		filename := fmt.Sprintf("img-%d%s", i, extForMime(dataURLMime(img.DataURL)))
		path, err := e.AddImage(img.DataURL, filename)
		if err != nil {
			continue
		}
		internalByURL[img.URL] = path
		if coverPath == "" {
			coverPath = path
		}
	}

	// Cover: fall back to a generated placeholder for image-less pages.
	if coverPath == "" {
		pngBytes, err := placeholderCover(titleOr(a.Title, "Untitled"))
		if err != nil {
			return nil, fmt.Errorf("cover: %w", err)
		}
		coverPath, err = e.AddImage(dataURLOf("image/png", pngBytes), "cover.png")
		if err != nil {
			return nil, fmt.Errorf("add cover: %w", err)
		}
	}
	if err := e.SetCover(coverPath, ""); err != nil {
		return nil, fmt.Errorf("set cover: %w", err)
	}

	// Article content with image srcs rewritten to embedded resources.
	body, err := articleBody(a, internalByURL)
	if err != nil {
		return nil, err
	}
	if _, err := e.AddSection(body, titleOr(a.Title, "Article"), "article.xhtml", ""); err != nil {
		return nil, fmt.Errorf("add section: %w", err)
	}

	var buf bytes.Buffer
	if _, err := e.WriteTo(&buf); err != nil {
		return nil, fmt.Errorf("write epub: %w", err)
	}
	return buf.Bytes(), nil
}

// cleanByline trims common Readability byline noise so it can be used as an
// author name: strips a leading "by" and drops a leading date (e.g.
// "2026-05-01 · Author Name" -> "Author Name").
func cleanByline(byline string) string {
	s := strings.TrimSpace(byline)
	if low := strings.ToLower(s); strings.HasPrefix(low, "by ") {
		s = strings.TrimSpace(s[len("by "):])
	}
	if len(s) >= len("2006-01-02") {
		if _, err := time.Parse("2006-01-02", s[:len("2006-01-02")]); err == nil {
			s = strings.TrimLeft(s[len("2006-01-02"):], " \t\n\r·|,–-—")
		}
	}
	return strings.TrimSpace(s)
}

// epubID derives a stable publication identifier from the source URL.
func epubID(uri string) string {
	sum := sha1.Sum([]byte(uri))
	return "lumen-" + hex.EncodeToString(sum[:])[:16]
}

func titleOr(title, fallback string) string {
	if strings.TrimSpace(title) == "" {
		return fallback
	}
	return title
}

// placeholderCover renders a simple 600x800 cover with the article title.
func placeholderCover(title string) ([]byte, error) {
	const (
		width  = 600
		height = 800
	)
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	draw.Draw(img, img.Bounds(), &image.Uniform{color.RGBA{24, 26, 32, 255}}, image.Point{}, draw.Src)

	face := basicfont.Face7x13
	white := image.NewUniform(color.RGBA{240, 240, 244, 255})
	grey := image.NewUniform(color.RGBA{160, 165, 175, 255})

	// Wrap the title to fit the page, max 6 lines.
	lines := wrapText(title, 46)
	if len(lines) > 6 {
		lines = lines[:6]
	}
	lineHeight := face.Metrics().Height.Ceil() + 6
	startY := height/2 - len(lines)*lineHeight/2

	for i, line := range lines {
		d := &font.Drawer{
			Dst:  img,
			Src:  white,
			Face: face,
			Dot:  fixed.P(48, startY+i*lineHeight),
		}
		d.DrawString(line)
	}
	d := &font.Drawer{
		Dst:  img,
		Src:  grey,
		Face: face,
		Dot:  fixed.P(48, height-60),
	}
	d.DrawString("generated by lumen")

	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// wrapText breaks s into lines of at most n runes, splitting on spaces.
func wrapText(s string, n int) []string {
	words := strings.FieldsFunc(s, func(r rune) bool { return unicode.IsSpace(r) })
	var lines []string
	var cur string
	for _, w := range words {
		if cur == "" {
			cur = w
			continue
		}
		if len([]rune(cur))+1+len([]rune(w)) > n {
			lines = append(lines, cur)
			cur = w
			continue
		}
		cur += " " + w
	}
	if cur != "" {
		lines = append(lines, cur)
	}
	if len(lines) == 0 {
		lines = []string{""}
	}
	return lines
}

// dataURLOf builds a "data:<mime>;base64,<data>" URL from raw bytes.
func dataURLOf(mime string, b []byte) string {
	return "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(b)
}

// dataURLMime extracts the MIME type from a data URL.
func dataURLMime(dataURL string) string {
	if !strings.HasPrefix(dataURL, "data:") {
		return ""
	}
	rest := dataURL[len("data:"):]
	if semi := strings.IndexByte(rest, ';'); semi > 0 {
		return rest[:semi]
	}
	return ""
}

// extForMime maps a MIME type to a file extension for the image resource.
func extForMime(mime string) string {
	switch mime {
	case "image/png":
		return ".png"
	case "image/jpeg", "image/jpg":
		return ".jpg"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	case "image/svg+xml":
		return ".svg"
	default:
		return ".img"
	}
}

// articleBody builds the XHTML fragment that goes between <body> tags of the
// article section, rewriting <img> srcs to the embedded resources and
// dropping images that could not be downloaded.
func articleBody(a *Article, internalByURL map[string]string) (string, error) {
	doc, err := html.Parse(strings.NewReader("<div id=\"lumen-content\">" + a.ContentHTML + "</div>"))
	if err != nil {
		return "", fmt.Errorf("parse article html: %w", err)
	}

	// Locate the wrapper div and its children.
	var content *html.Node
	var findContent func(*html.Node) bool
	findContent = func(n *html.Node) bool {
		if n.Type == html.ElementNode && n.Data == "div" {
			for _, attr := range n.Attr {
				if attr.Key == "id" && attr.Val == "lumen-content" {
					content = n
					return true
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if findContent(c) {
				return true
			}
		}
		return false
	}
	findContent(doc)
	if content == nil {
		return "", fmt.Errorf("article wrapper not found")
	}

	// Prepend the title as an h1 if the article doesn't start with a heading.
	first := content.FirstChild
	for first != nil && first.Type != html.ElementNode {
		first = first.NextSibling
	}
	if first == nil || !isHeading(first) {
		h1 := &html.Node{Type: html.ElementNode, Data: "h1"}
		h1.AppendChild(&html.Node{Type: html.TextNode, Data: titleOr(a.Title, "Article")})
		content.InsertBefore(h1, content.FirstChild)
	}

	// Rewrite <img> elements to the embedded resources.
	var rewrite func(*html.Node)
	rewrite = func(n *html.Node) {
		for c := n.FirstChild; c != nil; {
			next := c.NextSibling
			if c.Type == html.ElementNode && c.Data == "img" {
				url := ""
				for _, attr := range c.Attr {
					if attr.Key == "src" {
						url = attr.Val
						break
					}
				}
				if path, ok := internalByURL[url]; ok {
					c.Attr = []html.Attribute{{Key: "src", Val: path}}
				} else {
					n.RemoveChild(c) // image failed to download, drop it
				}
			} else {
				rewrite(c)
			}
			c = next
		}
	}
	rewrite(content)

	// Serialize the children back to an HTML fragment.
	var body bytes.Buffer
	for c := content.FirstChild; c != nil; c = c.NextSibling {
		if err := html.Render(&body, c); err != nil {
			return "", fmt.Errorf("render article: %w", err)
		}
	}
	return body.String(), nil
}

func isHeading(n *html.Node) bool {
	switch n.Data {
	case "h1", "h2", "h3":
		return true
	}
	return false
}

// epubFilename builds a safe download filename from the article title.
func epubFilename(a *Article) string {
	slug := strings.Builder{}
	prevDash := false
	for _, r := range strings.ToLower(titleOr(a.Title, "article")) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			slug.WriteRune(r)
			prevDash = false
		default:
			if !prevDash {
				slug.WriteByte('-')
				prevDash = true
			}
		}
	}
	name := strings.Trim(slug.String(), "-")
	if name == "" {
		name = "article"
	}
	return name + ".epub"
}
