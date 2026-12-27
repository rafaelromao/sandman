package portal

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"html/template"
	"path/filepath"
	"strings"
)

//go:embed portal.html portal_themes.json portal_state.js portal_scroll.js portal_diff.js portal_log.js
var portalAssets embed.FS

type portalThemeDef struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

var (
	portalThemeDefs           []portalThemeDef
	portalThemeOptionsHTML    template.HTML
	portalSupportedThemesJSON template.JS
	portalStateJS             template.JS
	portalScrollJS            template.JS
	portalDiffJS              template.JS
	portalLogJS               template.JS
	portalPageTemplate        = template.Must(template.New("portal.html").Funcs(template.FuncMap{
		"baseDir": baseDir,
	}).ParseFS(portalAssets, "portal.html"))
)

func baseDir(path string) string {
	if path == "" {
		return ""
	}
	cleaned := filepath.ToSlash(path)
	if idx := strings.LastIndex(cleaned, "/"); idx >= 0 {
		return cleaned[idx:]
	}
	return cleaned
}

func init() {
	data, err := portalAssets.ReadFile("portal_themes.json")
	if err != nil {
		panic(fmt.Sprintf("read portal themes: %v", err))
	}
	if err := json.Unmarshal(data, &portalThemeDefs); err != nil {
		panic(fmt.Sprintf("parse portal themes: %v", err))
	}

	values := make([]string, 0, len(portalThemeDefs))
	var options bytes.Buffer
	for _, theme := range portalThemeDefs {
		values = append(values, theme.ID)
		_, _ = fmt.Fprintf(&options, "<option value=\"%s\">%s</option>\n", template.HTMLEscapeString(theme.ID), template.HTMLEscapeString(theme.Label))
	}
	portalThemeOptionsHTML = template.HTML(options.String())
	b, err := json.Marshal(values)
	if err != nil {
		panic(fmt.Sprintf("marshal portal themes: %v", err))
	}
	portalSupportedThemesJSON = template.JS(b)

	stateJS, err := portalAssets.ReadFile("portal_state.js")
	if err != nil {
		panic(fmt.Sprintf("read portal state helper: %v", err))
	}
	portalStateJS = template.JS(stateJS)

	scrollJS, err := portalAssets.ReadFile("portal_scroll.js")
	if err != nil {
		panic(fmt.Sprintf("read portal scroll helper: %v", err))
	}
	portalScrollJS = template.JS(scrollJS)

	diffJS, err := portalAssets.ReadFile("portal_diff.js")
	if err != nil {
		panic(fmt.Sprintf("read portal diff helper: %v", err))
	}
	portalDiffJS = template.JS(diffJS)

	logJS, err := portalAssets.ReadFile("portal_log.js")
	if err != nil {
		panic(fmt.Sprintf("read portal log owner: %v", err))
	}
	portalLogJS = template.JS(logJS)
}
