// Library: OPDS 2.0 catalog + upload UI for the EPUB/document store.
//
// The library is a plain directory (DATA_PATH):
//   - GET  /opds          OPDS 2.0 JSON feed listing the documents
//   - GET  /opds/<name>   download a document
//   - GET  /upload        minimal upload UI (static HTML+JS)
//   - POST /upload        store one document (multipart form field "file")
//   - GET  /upload/files  JSON file listing for the UI
//
// All /opds and /upload routes are protected by static HTTP Basic auth
// (OPDS_USERNAME / OPDS_PASSWORD); auth is disabled when no password is set.
package main

import (
	"archive/zip"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

//go:embed static/upload.html
var uploadHTML []byte

const (
	opdsContentType = "application/opds+json"
	maxUploadBytes  = 200 << 20 // 200 MiB cap per upload
)

// ---------------------------------------------------------------------------
// OPDS 2.0 payload types
// ---------------------------------------------------------------------------

type opdsFeed struct {
	Metadata     opdsFeedMetadata  `json:"metadata"`
	Links        []opdsLink        `json:"links"`
	Publications []opdsPublication `json:"publications"`
}

type opdsFeedMetadata struct {
	ID            string `json:"id"`
	Title         string `json:"title"`
	Modified      string `json:"modified"`
	NumberOfItems int    `json:"numberOfItems"`
	ItemsPerPage  int    `json:"itemsPerPage"`
	CurrentPage   int    `json:"currentPage"`
	NumberOfPages int    `json:"numberOfPages"`
}

type opdsLink struct {
	Rel  string `json:"rel"`
	Href string `json:"href"`
	Type string `json:"type,omitempty"`
}

type opdsPublication struct {
	Metadata opdsPubMetadata `json:"metadata"`
	Links    []opdsLink      `json:"links"`
	Images   []opdsLink      `json:"images"`
}

type opdsPubMetadata struct {
	Identifier string       `json:"identifier"`
	Title      string       `json:"title"`
	Author     []opdsAuthor `json:"author,omitempty"`
	Language   string       `json:"language,omitempty"`
	Published  string       `json:"published,omitempty"`
	Modified   string       `json:"modified,omitempty"`
}

type opdsAuthor struct {
	Name string `json:"name"`
}

// ---------------------------------------------------------------------------
// Library
// ---------------------------------------------------------------------------

type library struct {
	dir      string
	username string
	password string
	authOn   bool
	pageSize int
	rl       *ipRateLimiter
}

func newLibrary(dir, username, password string, pageSize, authRate int) *library {
	if pageSize <= 0 {
		pageSize = 25
	}
	return &library{
		dir:      dir,
		username: username,
		password: password,
		authOn:   password != "",
		pageSize: pageSize,
		rl:       newIPRateLimiter(authRate),
	}
}

// doc is one file in the library.
type doc struct {
	name     string
	path     string
	size     int64
	modified time.Time
	mime     string // acquisition link media type ("" = application/octet-stream)
	title    string
	author   string
	lang     string
	pubDate  string
}

// mimeType returns the media type for a library file name. Go's mime package
// has no entry for .epub (and the container has no /etc/mime.types), so ebook
// formats get an explicit table; everything else falls back to
// mime.TypeByExtension and finally application/octet-stream.
func mimeType(name string) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".epub":
		return "application/epub+zip"
	case ".pdf":
		return "application/pdf"
	case ".mobi":
		return "application/x-mobipocket-ebook"
	case ".azw", ".azw3", ".azw4":
		return "application/vnd.amazon.ebook"
	case ".cbz":
		return "application/vnd.comicbook+zip"
	case ".cbr":
		return "application/vnd.comicbook-rar"
	case ".fb2":
		return "application/x-fictionbook+xml"
	case ".txt":
		return "text/plain; charset=utf-8"
	}
	if t := mime.TypeByExtension(strings.ToLower(filepath.Ext(name))); t != "" {
		return t
	}
	return "application/octet-stream"
}

// list scans DATA_PATH for documents (epub/pdf/...), newest first.
func (l *library) list() ([]doc, error) {
	entries, err := os.ReadDir(l.dir)
	if err != nil {
		return nil, err
	}
	var docs []doc
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		name := e.Name()
		d := doc{
			name:     name,
			path:     filepath.Join(l.dir, name),
			size:     info.Size(),
			modified: info.ModTime(),
			mime:     mimeType(name),
			title:    strings.TrimSuffix(name, filepath.Ext(name)),
		}
		if strings.EqualFold(filepath.Ext(name), ".epub") {
			d.readEPUBMetadata()
		}
		docs = append(docs, d)
	}
	sort.Slice(docs, func(i, j int) bool { return docs[i].modified.After(docs[j].modified) })
	return docs, nil
}

// readEPUBMetadata fills title/author/lang/dates from the EPUB's OPF file.
// Failures are silent: the filename-derived title stays.
func (d *doc) readEPUBMetadata() {
	zr, err := zip.OpenReader(d.path)
	if err != nil {
		return
	}
	defer zr.Close()

	opfPath := ""
	for _, f := range zr.File {
		if strings.EqualFold(filepath.Ext(f.Name), ".opf") {
			opfPath = f.Name
			break
		}
	}
	if opfPath == "" {
		return
	}
	rc, err := zr.Open(opfPath)
	if err != nil {
		return
	}
	defer rc.Close()
	body, err := io.ReadAll(rc)
	if err != nil {
		return
	}

	var pkg struct {
		Metadata struct {
			Titles   []string `xml:"http://purl.org/dc/elements/1.1/ title"`
			Creators []string `xml:"http://purl.org/dc/elements/1.1/ creator"`
			Langs    []string `xml:"http://purl.org/dc/elements/1.1/ language"`
			Dates    []string `xml:"http://purl.org/dc/elements/1.1/ date"`
			Metas    []struct {
				Property string `xml:"property,attr"`
				Value    string `xml:",chardata"`
			} `xml:"http://www.idpf.org/2007/opf meta"`
		} `xml:"metadata"`
	}
	if err := xml.Unmarshal(body, &pkg); err != nil {
		return
	}
	first := func(ss []string) string {
		if len(ss) == 0 {
			return ""
		}
		return strings.TrimSpace(ss[0])
	}
	if t := first(pkg.Metadata.Titles); t != "" {
		d.title = t
	}
	d.author = first(pkg.Metadata.Creators)
	d.lang = first(pkg.Metadata.Langs)
	d.pubDate = first(pkg.Metadata.Dates)
	for _, m := range pkg.Metadata.Metas {
		if m.Property == "dcterms:modified" && strings.TrimSpace(m.Value) != "" {
			d.modified, _ = time.Parse(time.RFC3339, strings.TrimSpace(m.Value))
			break
		}
	}
}

// save stores raw bytes in the library with a unique filename (duplicates
// become "name (1).ext") and returns the stored file name.
func (l *library) save(data []byte, suggestedName string) (string, error) {
	dst := uniquePath(l.dir, sanitizeFilename(suggestedName))
	if err := os.WriteFile(dst, data, 0o644); err != nil {
		return "", err
	}
	return filepath.Base(dst), nil
}

// ---------------------------------------------------------------------------
// Handlers
// ---------------------------------------------------------------------------

// requireAuth wraps a handler with static Basic auth (disabled if authOn==false)
// and a per-IP rate limit so password brute-forcing is slowed down.
func (l *library) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Rate limit first: it applies to the protected routes regardless of
		// whether the credentials are correct, and bad attempts cost tokens too.
		if !l.rl.allow(clientIP(r)) {
			w.Header().Set("Retry-After", "60")
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "rate limit exceeded, try again later"}, "application/json")
			return
		}
		if !l.authOn {
			next(w, r)
			return
		}
		user, pass, ok := r.BasicAuth()
		if !ok ||
			subtle.ConstantTimeCompare([]byte(user), []byte(l.username)) != 1 ||
			subtle.ConstantTimeCompare([]byte(pass), []byte(l.password)) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="lumen library", charset="UTF-8"`)
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "authentication required"}, "application/json")
			return
		}
		next(w, r)
	}
}

// handleFeed serves the OPDS 2.0 (JSON) catalog (GET /opds, optional ?page=N).
// OPDS 1.x (Atom XML) is not supported.
func (l *library) handleFeed(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	docs, err := l.list()
	if err != nil {
		http.Error(w, "cannot read library: "+err.Error(), http.StatusInternalServerError)
		return
	}

	page, err := parsePage(r.URL.Query().Get("page"))
	if err != nil {
		http.Error(w, "invalid page: "+err.Error(), http.StatusBadRequest)
		return
	}

	base := requestBaseURL(r)
	feedURL := base + "/opds"

	// Slice the requested page. Pages are 0-based per the OPDS 2.0 spec.
	total := len(docs)
	numPages := (total + l.pageSize - 1) / l.pageSize
	if numPages == 0 {
		numPages = 1
	}
	start := page * l.pageSize
	if start > total {
		start = total // page beyond the end -> empty publications
	}
	end := min(start+l.pageSize, total)
	pageDocs := docs[start:end]

	// Include the page param in self only when it is not the first page.
	selfURL := feedURL
	if page > 0 {
		selfURL = feedURL + "?page=" + strconv.Itoa(page)
	}
	prevURL := ""
	if page > 0 {
		prevURL = feedURL + "?page=" + strconv.Itoa(page-1)
	}
	nextURL := ""
	if page+1 < numPages {
		nextURL = feedURL + "?page=" + strconv.Itoa(page+1)
	}

	l.serveJSONFeed(w, base, selfURL, prevURL, nextURL, page, total, numPages, pageDocs)
}

// requestBaseURL rebuilds the scheme://host the client actually used, for the
// absolute hrefs in the feed. The service normally sits behind a
// TLS-terminating proxy, so r.TLS is nil even though the reader connected over
// https; the proxy announces the real scheme in X-Forwarded-Proto. Getting this
// wrong is not cosmetic: an http:// acquisition href makes an https client hop
// cross-origin to plain http, and clients (the Crosspoint reader among them)
// withhold Basic-auth credentials on a cross-origin redirect — the download
// then fails with 401 while the catalog itself lists fine.
func requestBaseURL(r *http.Request) string {
	scheme, host := "http", r.Host
	if r.TLS != nil {
		scheme = "https"
	}
	if p := firstForwardedValue(r.Header.Get("X-Forwarded-Proto")); p == "http" || p == "https" {
		scheme = p
	}
	if h := firstForwardedValue(r.Header.Get("X-Forwarded-Host")); h != "" {
		host = h
	}
	return scheme + "://" + host
}

// firstForwardedValue returns the first element of a comma-separated
// proxy header (X-Forwarded-* append a value per hop, client-last).
func firstForwardedValue(v string) string {
	if i := strings.IndexByte(v, ','); i >= 0 {
		v = v[:i]
	}
	return strings.ToLower(strings.TrimSpace(v))
}

// serveJSONFeed renders the OPDS 2.0 (JSON) catalog.
func (l *library) serveJSONFeed(w http.ResponseWriter, base, selfURL, prevURL, nextURL string, page, total, numPages int, pageDocs []doc) {
	links := []opdsLink{
		{Rel: "self", Href: selfURL, Type: opdsContentType},
		{Rel: "start", Href: base + "/opds", Type: opdsContentType},
	}
	if prevURL != "" {
		links = append(links, opdsLink{Rel: "previous", Href: prevURL, Type: opdsContentType})
	}
	if nextURL != "" {
		links = append(links, opdsLink{Rel: "next", Href: nextURL, Type: opdsContentType})
	}

	feed := opdsFeed{
		Metadata: opdsFeedMetadata{
			ID:            "urn:lumen:library",
			Title:         "Lumen library",
			Modified:      time.Now().UTC().Format(time.RFC3339),
			NumberOfItems: total,
			ItemsPerPage:  l.pageSize,
			CurrentPage:   page,
			NumberOfPages: numPages,
		},
		Links:        links,
		Publications: make([]opdsPublication, 0, len(pageDocs)),
	}

	for _, d := range pageDocs {
		href := base + "/opds/" + url.PathEscape(d.name)
		feed.Publications = append(feed.Publications, opdsPublication{
			Metadata: opdsPubMetadata{
				Identifier: "urn:lumen:" + url.QueryEscape(d.name),
				Title:      d.title,
				Author:     authorList(d.author),
				Language:   d.lang,
				Published:  d.pubDate,
				Modified:   d.modified.UTC().Format(time.RFC3339),
			},
			Links: []opdsLink{
				{Rel: "self", Href: href, Type: d.mime},
				{Rel: "http://opds-spec.org/acquisition", Href: href, Type: d.mime},
			},
			Images: []opdsLink{},
		})
	}

	writeJSON(w, http.StatusOK, feed, opdsContentType)
}

// parsePage parses a 0-based page number; empty means the first page (0).
func parsePage(s string) (int, error) {
	if s == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("page must be a non-negative integer")
	}
	return n, nil
}

// handleGet serves a document from the library (GET /opds/<name>).
// An empty name (/opds/ with a trailing slash, as some clients request) is
// treated as the catalog feed itself.
func (l *library) handleGet(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/opds/")
	name = filepath.Base(name) // defense in depth against traversal
	if name == "" || name == "." || name == "/" {
		l.handleFeed(w, r)
		return
	}
	full := filepath.Join(l.dir, name)

	f, err := os.Open(full)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.IsDir() {
		http.NotFound(w, r)
		return
	}

	w.Header().Set("Content-Type", mimeType(name))
	// Content-Disposition is advisory; most readers download anyway
	w.Header().Set("Content-Disposition", `attachment; filename="`+strings.ReplaceAll(name, `"`, "")+`"`)
	http.ServeContent(w, r, name, info.ModTime(), f)
}

// handleUpload serves the upload UI (GET) or stores one document (POST).
func (l *library) handleUpload(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(uploadHTML)
	case http.MethodPost:
		l.handleUploadPost(w, r)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleUploadPost stores one multipart document into DATA_PATH.
func (l *library) handleUploadPost(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes)
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid multipart form: " + err.Error()}, "application/json")
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": `missing file field "file"`}, "application/json")
		return
	}
	defer file.Close()

	name := sanitizeFilename(header.Filename)
	dst := uniquePath(l.dir, name)

	out, err := os.Create(dst)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()}, "application/json")
		return
	}
	n, err := io.Copy(out, file)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(dst)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()}, "application/json")
		return
	}
	log.Printf("uploaded %s (%d bytes)", filepath.Base(dst), n)
	writeJSON(w, http.StatusCreated, map[string]string{"name": filepath.Base(dst), "size": fmt.Sprintf("%d", n)}, "application/json")
}

// handleListFiles returns a JSON listing for the upload UI.
func (l *library) handleListFiles(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	docs, err := l.list()
	if err != nil {
		http.Error(w, "cannot read library: "+err.Error(), http.StatusInternalServerError)
		return
	}
	out := make([]map[string]any, 0, len(docs))
	for _, d := range docs {
		out = append(out, map[string]any{
			"name":     d.name,
			"size":     d.size,
			"modified": d.modified.UTC().Format(time.RFC3339),
		})
	}
	writeJSON(w, http.StatusOK, out, "application/json")
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func authorList(a string) []opdsAuthor {
	if strings.TrimSpace(a) == "" {
		return nil
	}
	return []opdsAuthor{{Name: a}}
}

// sanitizeFilename keeps only the base name and strips problematic characters.
func sanitizeFilename(name string) string {
	name = filepath.Base(strings.TrimSpace(name))
	name = strings.Map(func(r rune) rune {
		if r < 32 || strings.ContainsRune(`\/:*?"<>|`, r) {
			return -1
		}
		return r
	}, name)
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == ".." {
		return "document.epub"
	}
	if len(name) > 200 {
		ext := filepath.Ext(name)
		name = name[:200-len(ext)] + ext
	}
	return name
}

// uniquePath returns dst, or dst (1), dst (2), ... if dst already exists.
func uniquePath(dir, name string) string {
	p := filepath.Join(dir, name)
	if _, err := os.Stat(p); os.IsNotExist(err) {
		return p
	}
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for i := 1; ; i++ {
		cand := filepath.Join(dir, fmt.Sprintf("%s (%d)%s", stem, i, ext))
		if _, err := os.Stat(cand); os.IsNotExist(err) {
			return cand
		}
	}
}

func writeJSON(w http.ResponseWriter, status int, v any, contentType string) {
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}
