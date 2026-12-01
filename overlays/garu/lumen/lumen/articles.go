// Article extraction: headless-Chromium page loading + Mozilla Readability
// parsing. /article?uri=… extracts a page, builds an EPUB with embedded
// images and stores it in the library for the OPDS catalog.
package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/playwright-community/playwright-go"
)

//go:embed readability/Readability.js
var readabilityJS string

//go:embed static/article.html
var articleHTML []byte

// maxImages limits how many images we return / base64-encode per request.
const maxImages = 30

// maxImageBytes caps each base64-encoded image (default 4 MiB).
const maxImageBytes = 4 << 20
const defaultUA = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/148.0.0.0 Safari/537.36"

const extractScript = `() => {
  const reader = new Readability(document.cloneNode(true));
  const article = reader.parse();
  if (!article) {
    return null;
  }
  const doc = new DOMParser().parseFromString(article.content, 'text/html');
  const images = [];
  for (const img of doc.querySelectorAll('img')) {
    const src = img.getAttribute('src') || img.getAttribute('data-src') || img.currentSrc || '';
    if (!src) continue;
    let abs;
    try {
      abs = new URL(src, document.baseURI).href;
    } catch {
      continue;
    }
    images.push({ url: abs, alt: img.getAttribute('alt') || '' });
  }
  return {
    title: article.title || '',
    byline: article.byline || '',
    excerpt: article.excerpt || '',
    siteName: article.siteName || '',
    lang: article.lang || '',
    publishedTime: article.publishedTime || '',
    textContent: article.textContent || '',
    contentHtml: article.content || '',
    images: images,
  };
}`

// fetchAsDataURL runs inside the page and turns an image URL into a data URL.
const fetchAsDataURL = `async (url) => {
  try {
    const resp = await fetch(url, { credentials: 'omit', redirect: 'follow' });
    if (!resp.ok) return null;
    const blob = await resp.blob();
    if (blob.size > %d) return null;
    return await new Promise((resolve) => {
      const fr = new FileReader();
      fr.onloadend = () => resolve(fr.result);
      fr.readAsDataURL(blob);
    });
  } catch {
    return null;
  }
}`

// scrollScript walks the page to the bottom to force lazy image loads,
// then returns to the top.
const scrollScript = `(async () => {
  const step = window.innerHeight * 0.8;
  for (let y = 0; y < document.body.scrollHeight; y += step) {
    window.scrollTo(0, y);
    await new Promise(r => setTimeout(r, 60));
  }
  window.scrollTo(0, 0);
})()`

// Image is a single extracted image, base64-embedded for the EPUB.
type Image struct {
	URL      string `json:"url"`
	Alt      string `json:"alt,omitempty"`
	DataURL  string `json:"dataUrl,omitempty"` // base64 data URL embedded in the EPUB
	MimeType string `json:"mimeType,omitempty"`
}

// Article is the internal extraction result (also used for error payloads).
type Article struct {
	URL           string  `json:"url"`
	Title         string  `json:"title,omitempty"`
	Byline        string  `json:"byline,omitempty"`
	Excerpt       string  `json:"excerpt,omitempty"`
	SiteName      string  `json:"siteName,omitempty"`
	Lang          string  `json:"lang,omitempty"`
	PublishedTime string  `json:"publishedTime,omitempty"`
	TextContent   string  `json:"textContent"`
	ContentHTML   string  `json:"contentHtml,omitempty"`
	Images        []Image `json:"images"`
	DurationMS    int64   `json:"durationMs"`
	Error         string  `json:"error,omitempty"`
}

// service owns the shared headless browser and the article pipeline.
type service struct {
	browser playwright.Browser
	saveTo  func(data []byte, suggestedName string) (string, error)
}

func (s *service) handleHealth(w http.ResponseWriter, r *http.Request) {
	json.NewEncoder(w).Encode(map[string]any{
		"status":  "ok",
		"browser": "chromium",
	})
}

// handleArticleUI serves the extraction UI (GET /article without ?uri=) and
// the save endpoint itself (GET /article?uri=...). Both are behind
// requireAuth, so extraction is not exposed on an open route.
func (s *service) handleArticleUI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if _, ok := r.URL.Query()["uri"]; ok {
		s.handleSaveArticle(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(articleHTML)
}

// handleSaveArticle extracts ?uri=, builds an EPUB with embedded images and
// stores it in the library, so it lands in the OPDS catalog for the e-reader
// (GET /article?uri=...). It never streams the file to the client.
func (s *service) handleSaveArticle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	start := time.Now()
	writeJSON := func(status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(v)
	}
	// stamp sets the extraction duration on error payloads.
	stamp := func(a *Article) *Article {
		a.DurationMS = time.Since(start).Milliseconds()
		return a
	}

	raw := r.URL.Query().Get("uri")
	if raw == "" {
		writeJSON(http.StatusBadRequest, stamp(&Article{Error: "missing required query parameter: uri"}))
		return
	}

	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		writeJSON(http.StatusBadRequest, stamp(&Article{Error: "uri must be an absolute http(s) URL"}))
		return
	}

	timeout := 30 * time.Second
	if t := r.URL.Query().Get("timeout"); t != "" {
		if ms, err := time.ParseDuration(t + "ms"); err == nil && ms > 0 && ms < 2*time.Minute {
			timeout = ms
		}
	}

	ep, err := s.extract(r.Context(), u.String(), timeout)
	if err != nil {
		writeJSON(http.StatusBadGateway, stamp(&Article{URL: u.String(), Error: err.Error()}))
		return
	}
	ep.URL = u.String()
	data, err := buildEpub(ep)
	if err != nil {
		writeJSON(http.StatusInternalServerError, stamp(&Article{URL: u.String(), Error: "epub generation: " + err.Error()}))
		return
	}
	if s.saveTo == nil {
		writeJSON(http.StatusInternalServerError, stamp(&Article{URL: u.String(), Error: "epub saving is not configured"}))
		return
	}
	name, err := s.saveTo(data, epubFilename(ep))
	if err != nil {
		writeJSON(http.StatusInternalServerError, stamp(&Article{URL: u.String(), Error: "save to library: " + err.Error()}))
		return
	}
	writeJSON(http.StatusCreated, &saveResult{
		URL:     u.String(),
		Title:   ep.Title,
		Saved:   name,
		OPDSURL: "/opds/" + url.PathEscape(name),
		Size:    int64(len(data)),
	})
}

// saveResult is the JSON payload returned when the EPUB is stored in the
// library.
type saveResult struct {
	URL     string `json:"url"`
	Title   string `json:"title"`
	Saved   string `json:"saved"`   // file name inside the library
	OPDSURL string `json:"opdsUrl"` // relative catalog path
	Size    int64  `json:"size"`
}

// extract runs the whole browser pipeline for one URL, embedding images as
// base64 data URLs in the returned article.
func (s *service) extract(ctx context.Context, uri string, timeout time.Duration) (*Article, error) {
	// A fresh context per request keeps storage/cookies isolated.
	bctx, err := s.browser.NewContext(playwright.BrowserNewContextOptions{
		UserAgent: playwright.String(defaultUA),
		Viewport:  &playwright.Size{Width: 1366, Height: 900},
	})
	if err != nil {
		return nil, fmt.Errorf("create browser context: %w", err)
	}
	defer bctx.Close()

	page, err := bctx.NewPage()
	if err != nil {
		return nil, fmt.Errorf("create page: %w", err)
	}

	// Navigate. "load" is reliable; network-idle is best-effort afterwards.
	if _, err := page.Goto(uri, playwright.PageGotoOptions{
		WaitUntil: playwright.WaitUntilStateLoad,
		Timeout:   playwright.Float(float64(timeout.Milliseconds())),
	}); err != nil {
		return nil, fmt.Errorf("navigate: %w", err)
	}
	// Wait a bit for late/lazy resources, then scroll to trigger
	// lazy-loaded images below the fold.
	_ = page.WaitForLoadState(playwright.PageWaitForLoadStateOptions{
		State:   playwright.LoadStateNetworkidle,
		Timeout: playwright.Float(4000),
	})
	_, _ = page.Evaluate(scrollScript)

	// Inject Mozilla Readability (Firefox reader mode engine).
	if _, err := page.AddScriptTag(playwright.PageAddScriptTagOptions{
		Content: playwright.String(readabilityJS),
	}); err != nil {
		return nil, fmt.Errorf("inject readability: %w", err)
	}

	res, err := page.Evaluate(extractScript)
	if err != nil {
		return nil, fmt.Errorf("extract article: %w", err)
	}
	if res == nil {
		return nil, fmt.Errorf("readability could not parse the page")
	}

	// The evaluate result is a plain map; re-marshal into our struct.
	buf, err := json.Marshal(res)
	if err != nil {
		return nil, fmt.Errorf("marshal extraction result: %w", err)
	}
	a := &Article{}
	if err := json.Unmarshal(buf, a); err != nil {
		return nil, fmt.Errorf("unmarshal extraction result: %w", err)
	}

	if len(a.Images) > 0 {
		s.embedImages(page, a)
	}
	return a, nil
}

// embedImages fetches each image inside the page and attaches a data URL.
// Failures are silent — the URL is still returned without base64 data.
func (s *service) embedImages(page playwright.Page, a *Article) {
	limit := len(a.Images)
	if limit > maxImages {
		limit = maxImages
	}
	for i := 0; i < limit; i++ {
		dataURL, err := page.Evaluate(fmt.Sprintf(fetchAsDataURL, maxImageBytes), a.Images[i].URL)
		if err != nil || dataURL == nil {
			continue
		}
		ds, ok := dataURL.(string)
		if !ok || !strings.HasPrefix(ds, "data:") {
			continue
		}
		a.Images[i].DataURL = ds
		if semicolon := strings.IndexByte(ds, ';'); semicolon > 5 {
			a.Images[i].MimeType = strings.TrimPrefix(ds[5:semicolon], ":")
		}
	}
}
