package web

import (
	"regexp"
	"strings"
	"testing"
)

// TestPageAssets guards against SVG IDs shadowing controls such as the download link.
func TestPageAssets(t *testing.T) {
	page, err := assets.ReadFile("static/index.html")
	if err != nil {
		t.Fatal(err)
	}
	script, err := assets.ReadFile("static/app.js")
	if err != nil {
		t.Fatal(err)
	}
	html := string(page)
	ids := make(map[string]bool)
	for _, match := range regexp.MustCompile(`\sid=["']([^"']+)["']`).FindAllStringSubmatch(html, -1) {
		id := match[1]
		if ids[id] {
			t.Errorf("duplicate id %q", id)
		}
		ids[id] = true
	}
	for _, match := range regexp.MustCompile(`<use href="#([^"]+)"`).FindAllStringSubmatch(html+string(script), -1) {
		if !strings.Contains(html, `<symbol id="`+match[1]+`"`) {
			t.Errorf("missing SVG symbol %q", match[1])
		}
	}
	for _, match := range regexp.MustCompile(`(?:src|href)="/([^"]+)"`).FindAllStringSubmatch(html, -1) {
		if _, err := assets.ReadFile("static/" + match[1]); err != nil {
			t.Error(err)
		}
	}
}
