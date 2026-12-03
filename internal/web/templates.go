package web

import (
	"bytes"
	"embed"
	"fmt"
	"html/template"
	"net/http"
)

//go:embed templates/*.html
var templateFS embed.FS

type templates struct {
	pages map[string]*template.Template
}

func loadTemplates() (*templates, error) {
	funcMap := template.FuncMap{
		"hasID": func(ids []int64, target int64) bool {
			for _, id := range ids {
				if id == target {
					return true
				}
			}
			return false
		},
		"add1": func(i int) int {
			return i + 1
		},
	}
	pageFiles := []string{"home.html", "interest.html", "event.html", "digest.html", "digests.html", "material_detail.html", "search.html", "login.html", "admin.html", "materials.html", "diagnostics.html", "jobs.html"}
	pages := make(map[string]*template.Template, len(pageFiles))
	for _, name := range pageFiles {
		t, err := template.New("layout").Funcs(funcMap).ParseFS(templateFS, "templates/layout.html", "templates/"+name)
		if err != nil {
			return nil, fmt.Errorf("parse template %s: %w", name, err)
		}
		pages[name] = t
	}
	return &templates{pages: pages}, nil
}

func (t *templates) render(w http.ResponseWriter, status int, page string, data any) {
	tmpl, ok := t.pages[page]
	if !ok {
		http.Error(w, "template not found", http.StatusInternalServerError)
		return
	}
	var buf bytes.Buffer
	if err := tmpl.ExecuteTemplate(&buf, "layout", data); err != nil {
		http.Error(w, "render error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = buf.WriteTo(w)
}
