package web

import (
	"io/fs"
	"regexp"
	"testing"
)

// TestPagesReferenceEmbeddedFiles catches a script or stylesheet that a page
// loads but the embed directive does not include: the desktop app serves
// only embedded files, so such a page breaks there and nowhere else.
func TestPagesReferenceEmbeddedFiles(t *testing.T) {
	ref := regexp.MustCompile(`(?:src|href)="/([A-Za-z0-9._-]+\.(?:js|css|svg))"`)
	pages, err := fs.Glob(FS, "*.html")
	if err != nil {
		t.Fatal(err)
	}
	for _, page := range pages {
		raw, err := FS.ReadFile(page)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range ref.FindAllStringSubmatch(string(raw), -1) {
			if _, err := fs.Stat(FS, m[1]); err != nil {
				t.Errorf("%s loads /%s, which is not embedded", page, m[1])
			}
		}
	}
}

func TestStylesheetsReferenceEmbeddedFonts(t *testing.T) {
	ref := regexp.MustCompile(`url\("/([A-Za-z0-9._/-]+\.woff2)"\)`)
	styles, err := fs.Glob(FS, "*.css")
	if err != nil {
		t.Fatal(err)
	}
	for _, sheet := range styles {
		raw, err := FS.ReadFile(sheet)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range ref.FindAllStringSubmatch(string(raw), -1) {
			if _, err := fs.Stat(FS, m[1]); err != nil {
				t.Errorf("%s loads /%s, which is not embedded", sheet, m[1])
			}
		}
	}
}

// TestPagesHaveNoInlineScript guards the CSP: securityHeaders() sends
// `default-src 'self'` with no 'unsafe-inline', so an inline <script> in a page
// is dropped by the webview at runtime while still passing every other test.
// Boot preferences therefore live in boot.js.
func TestPagesHaveNoInlineScript(t *testing.T) {
	inline := regexp.MustCompile(`<script(?:\s[^>]*)?>`)
	pages, err := fs.Glob(FS, "*.html")
	if err != nil {
		t.Fatal(err)
	}
	for _, page := range pages {
		raw, err := FS.ReadFile(page)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range inline.FindAllString(string(raw), -1) {
			if !regexp.MustCompile(`\ssrc=`).MatchString(m) {
				t.Errorf("%s has an inline <script> (%s) that the CSP blocks; use an external file", page, m)
			}
		}
	}
}
