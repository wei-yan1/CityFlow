package web

import (
	"embed"
	"io/fs"
	"net/http"
)

// The web tree is one application with role workspaces. Shared code lives in
// shared/, never in a per-role copy.
//
//go:embed auth user rider merchant platform shared assets
var files embed.FS

func AssetsHandler() http.Handler {
	return staticHandler("assets", "/assets/")
}

// SharedAssetsHandler serves the API client, auth helpers, map helpers and
// common styles that every role workspace uses.
func SharedAssetsHandler() http.Handler {
	return staticHandler("shared", "/assets/shared/")
}

func UserCouponsAssetsHandler() http.Handler {
	return staticHandler("user/coupons/assets", "/user/coupons/assets/")
}

func staticHandler(dir, prefix string) http.Handler {
	sub, err := fs.Sub(files, dir)
	if err != nil {
		panic(err)
	}
	return http.StripPrefix(prefix, http.FileServer(http.FS(sub)))
}

func ServePage(w http.ResponseWriter, name string) {
	content, err := files.ReadFile(name)
	if err != nil {
		http.Error(w, "page unavailable", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(content)
}

// ServeFavicon answers the browser's automatic /favicon.ico request. Keeping
// it in the embedded web tree means the route works in every deployment mode.
func ServeFavicon(w http.ResponseWriter) {
	content, err := files.ReadFile("assets/favicon.svg")
	if err != nil {
		http.Error(w, "favicon unavailable", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "image/svg+xml")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = w.Write(content)
}
