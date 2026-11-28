package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/hbroek/wako/internal/img"
	"github.com/hbroek/wako/internal/render"
	"github.com/hbroek/wako/internal/store"
)

// cutMD strips a ".md" suffix, which forces the Markdown representation.
func cutMD(p string) (string, bool) {
	if strings.HasSuffix(p, ".md") {
		return strings.TrimSuffix(p, ".md"), true
	}
	return p, false
}

func (s *Server) space(w http.ResponseWriter, r *http.Request, slug, rest string) {
	feed := strings.Trim(rest, "/") == "_feed"
	anonymous := s.auth != nil && s.principal(r) == nil
	sp, err := s.st.GetSpace(slug)
	if err != nil {
		if feed && anonymous {
			s.challengeFeed(w) // the same answer whether or not the space exists
			return
		}
		s.fail(w, err)
		return
	}
	acc := s.access(r, sp)
	if !acc.Read {
		if feed && anonymous {
			s.challengeFeed(w)
			return
		}
		http.NotFound(w, r) // do not reveal private spaces
		return
	}
	if feed {
		s.spaceFeed(w, r, sp)
		return
	}
	if first, tail, _ := strings.Cut(strings.Trim(rest, "/"), "/"); first == "_assets" {
		s.assets(w, r, sp, acc, tail)
		return
	}
	if first, tail, _ := strings.Cut(strings.Trim(rest, "/"), "/"); first == "_proposals" {
		s.proposalsRoute(w, r, sp, acc, tail)
		return
	}
	path, forceMD := cutMD(strings.Trim(rest, "/"))
	if strings.HasPrefix(path, "_") || strings.Contains(path, "/_") {
		http.NotFound(w, r)
		return
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		s.getPage(w, r, sp, acc, path, forceMD)
	case http.MethodOptions:
		// The same answer as HEAD would give: a page is a container only if it has children.
		container, missing := path == "", false
		if path != "" {
			if pg, err := sp.GetPage(path); err == nil {
				container = pg.HasChildren
			} else {
				missing = true
			}
		}
		s.setCaps(w, sp, acc, kindOf(path), path, container)
		if missing && acc.Write { // a page that is not there yet can be created, nothing more
			w.Header().Set("Allow", "GET, HEAD, PUT, OPTIONS")
		}
		w.WriteHeader(http.StatusNoContent)
	case http.MethodPut, http.MethodPatch, http.MethodPost, http.MethodDelete:
		if !acc.Write {
			if acc.Suggest && suggestable(r) {
				s.suggest(w, r, sp, path)
				return
			}
			s.setCaps(w, sp, acc, kindOf(path), path, true)
			s.deny(w, r)
			return
		}
		switch r.Method {
		case http.MethodPut:
			s.putPage(w, r, sp, path)
		case http.MethodPatch:
			s.patchPage(w, r, sp, path)
		case http.MethodPost:
			s.postPage(w, r, sp, path)
		default:
			s.deletePage(w, r, sp, path)
		}
	default:
		s.setCaps(w, sp, acc, kindOf(path), path, true)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func kindOf(path string) string {
	if path == "" {
		return "root"
	}
	return "page"
}

type pageJSON struct {
	Path      string `json:"path"`
	Title     string `json:"title"`
	Body      string `json:"body"`
	Version   int64  `json:"version"`
	UpdatedAt string `json:"updated_at"`
	Children  []link `json:"children"`
}

type link struct {
	Title string `json:"title"`
	Path  string `json:"path"`
	URL   string `json:"-"`
}

func (s *Server) getPage(w http.ResponseWriter, r *http.Request, sp *store.Space, acc Access, path string, forceMD bool) {
	rep := negotiate(r.Header.Get("Accept"))
	if forceMD {
		rep = reprMD
	}

	var page *store.Page
	if path != "" {
		var err error
		page, err = sp.GetPage(path)
		if errors.Is(err, store.ErrInvalid) {
			err = store.ErrNotFound
		}
		if err != nil {
			if errors.Is(err, store.ErrNotFound) && store.IsAssetName(path) {
				// An image used by a page in this directory is served here, next to
				// the page, exactly where a relative ![alt](name) in its Markdown
				// points, although only one copy is stored.
				dir, name := parentPath(path), path[strings.LastIndex(path, "/")+1:]
				if a, ierr := sp.SiblingImage(dir, name); ierr == nil {
					s.serveAsset(w, r, sp, a.ID, false)
					return
				}
			}
			if errors.Is(err, store.ErrNotFound) {
				if acc.Write {
					s.setCaps(w, sp, acc, "page", path, false)
					w.Header().Set("Allow", "GET, HEAD, PUT, OPTIONS")
				}
				if rep == reprHTML {
					s.missingPage(w, r, sp, acc, path)
					return
				}
			}
			s.fail(w, err)
			return
		}
	}
	kids, err := sp.Children(path)
	if err != nil {
		s.fail(w, err)
		return
	}
	s.setCaps(w, sp, acc, kindOf(path), path, len(kids) > 0)
	q := r.URL.Query()
	if rep == reprNone || (rep == reprDiff && !(q.Has("diff") && page != nil)) {
		http.Error(w, "not acceptable", http.StatusNotAcceptable)
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	if page != nil {
		switch {
		case q.Has("history"):
			s.historyPage(w, r, sp, acc, page, rep)
			return
		case q.Has("rev"):
			s.revisionPage(w, r, sp, acc, page, rep, q.Get("rev"))
			return
		case q.Has("diff"):
			s.diffPage(w, r, sp, acc, page, rep)
			return
		}
	}

	var links []link
	for _, k := range kids {
		links = append(links, link{Title: k.Title, Path: k.Path, URL: s.u(sp.Slug, k.Path)})
	}

	// The space root is generated, so it has no ETag.
	// HTML embeds the navigation tree, which changes with other pages, so only
	// the page's own representations (Markdown, JSON) are validated by ETag.
	if page != nil && rep != reprHTML {
		etag := etagFor(page.Version, rep)
		w.Header().Set("ETag", etag)
		w.Header().Set("Last-Modified", page.UpdatedAt.UTC().Format(http.TimeFormat))
		if inm := r.Header.Get("If-None-Match"); inm != "" && etagMatch(inm, etag) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}

	switch rep {
	case reprMD:
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8; variant=GFM")
		if page != nil {
			io.WriteString(w, page.Body)
			return
		}
		var b strings.Builder
		fmt.Fprintf(&b, "# %s\n\n", sp.Title)
		for _, l := range links {
			fmt.Fprintf(&b, "- [%s](%s)\n", l.Title, l.URL)
		}
		io.WriteString(w, b.String())
	case reprJSON:
		out := pageJSON{Path: path, Title: sp.Title, Children: links}
		if out.Children == nil {
			out.Children = []link{}
		}
		if page != nil {
			out.Title, out.Body, out.Version = page.Title, page.Body, page.Version
			out.UpdatedAt = page.UpdatedAt.UTC().Format("2006-01-02T15:04:05Z")
		}
		writeJSON(w, 200, out)
	case reprHTML:
		s.htmlPage(w, r, sp, acc, path, page, links)
	}
}

func (s *Server) htmlPage(w http.ResponseWriter, r *http.Request, sp *store.Space, acc Access, path string, page *store.Page, kids []link) {
	title := sp.Title
	if page != nil {
		title = page.Title
	}
	d := s.newData(r, sp, acc, path, title)
	d.Children = kids
	d.Crumbs = s.crumbs(sp, path)
	d.PageURL = s.u(sp.Slug, path)
	d.ParentURL = s.u(sp.Slug, parentPath(path)) + "/"
	if path == "" {
		d.PageURL += "/"
	}
	if page != nil {
		d.Version, d.HasKids = page.Version, page.HasChildren
		d.MDURL = d.PageURL + ".md"
	}

	q := r.URL.Query()
	switch {
	case (acc.Write || acc.Suggest) && q.Has("edit") && page != nil:
		d.Mode, d.Source = "edit", page.Body
		s.renderHTML(w, "editor", d)
	case (acc.Write || acc.Suggest) && q.Has("create"):
		d.Mode = "create"
		s.renderHTML(w, "editor", d)
	case path == "" && q.Has("changes"):
		list, err := s.recentChanges(r, sp.Slug, 100)
		if err != nil {
			s.fail(w, err)
			return
		}
		d.Changes = s.changeRows(list)
		d.Title = "Recent changes"
		s.renderHTML(w, "changes", d)
	case path == "" && q.Has("broken"):
		list, err := s.brokenLinks(r, sp)
		if err != nil {
			s.fail(w, err)
			return
		}
		d.Broken = list
		d.Title = "Broken links"
		s.renderHTML(w, "broken", d)
	case acc.Admin && path == "" && q.Has("settings"):
		s.renderHTML(w, "settings", d)
	case q.Has("print"):
		body, err := s.printBody(r, sp, path, page)
		if err != nil {
			s.fail(w, err)
			return
		}
		d.Body, d.Print = body, true
		s.renderHTML(w, "page", d)
	default:
		if page != nil {
			bound, err := sp.Bindings(page.ID)
			if err != nil {
				s.fail(w, err)
				return
			}
			html, err := s.renderPage(r, sp, page.Path, page.Body, bound, false)
			if err != nil {
				s.fail(w, err)
				return
			}
			d.Body = tmplHTML(html)
		}
		s.renderHTML(w, "page", d)
	}
}

func parentPath(p string) string {
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[:i]
	}
	return ""
}

func (s *Server) crumbs(sp *store.Space, path string) []link {
	out := []link{{Title: sp.Title, URL: s.u(sp.Slug) + "/"}}
	acc := ""
	for _, seg := range strings.Split(path, "/") {
		if seg == "" {
			continue
		}
		acc = strings.TrimPrefix(acc+"/"+seg, "/")
		out = append(out, link{Title: seg, URL: s.u(sp.Slug, acc)})
	}
	return out
}

func (s *Server) putPage(w http.ResponseWriter, r *http.Request, sp *store.Space, path string) {
	if path == "" {
		w.Header().Set("Allow", "GET, HEAD, POST, OPTIONS")
		http.Error(w, "cannot PUT the space root", http.StatusMethodNotAllowed)
		return
	}
	if !markdownType(r) {
		http.Error(w, "Content-Type must be text/markdown", http.StatusUnsupportedMediaType)
		return
	}
	var c store.Cond
	if im := r.Header.Get("If-Match"); im != "" {
		if strings.TrimSpace(im) == "*" {
			if _, err := sp.GetPage(path); err != nil {
				s.fail(w, store.ErrVersion)
				return
			}
		} else {
			v, ok := parseVersion(im)
			if !ok {
				s.fail(w, store.ErrVersion)
				return
			}
			c.IfMatch = &v
		}
	}
	if strings.TrimSpace(r.Header.Get("If-None-Match")) == "*" {
		c.MustNotExist = true
	}
	body, ok := readBody(w, r)
	if !ok {
		return
	}
	body, stubs := expandShortLinks(sp, path, body)
	page, created, err := sp.PutPage(path, titleFor(body, path), body, refsOf(body), s.cond(r, c))
	if errors.Is(err, store.ErrExists) {
		err = store.ErrVersion // If-None-Match: * failed
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	createStubs(sp, stubs, s.actor(r))
	w.Header().Set("ETag", etagFor(page.Version, reprMD))
	w.Header().Set("Location", s.u(sp.Slug, page.Path))
	if created {
		w.WriteHeader(http.StatusCreated)
	} else {
		w.WriteHeader(http.StatusOK)
	}
}

func (s *Server) postPage(w http.ResponseWriter, r *http.Request, sp *store.Space, path string) {
	q := r.URL.Query()
	if q.Has("reorder") {
		var in struct {
			Order []string `json:"order"`
		}
		raw, ok := readBody(w, r)
		if !ok {
			return
		}
		if err := json.Unmarshal([]byte(raw), &in); err != nil {
			http.Error(w, "bad JSON: want {\"order\":[slugs]}", http.StatusBadRequest)
			return
		}
		if err := sp.Reorder(path, in.Order); err != nil {
			s.fail(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if q.Has("restore") {
		s.restorePage(w, r, sp, path)
		return
	}
	if q.Has("move") {
		if path == "" {
			http.Error(w, "cannot move the space root", http.StatusBadRequest)
			return
		}
		to := strings.Trim(q.Get("move"), "/")
		to, _ = cutMD(to)
		page, _, err := sp.MovePageRewriting(path, to, s.moveRewriter(r, sp), s.actor(r))
		if err != nil {
			s.fail(w, err)
			return
		}
		w.Header().Set("Location", s.u(sp.Slug, page.Path))
		w.Header().Set("ETag", etagFor(page.Version, reprMD))
		w.WriteHeader(http.StatusOK)
		return
	}

	if path != "" {
		if _, err := sp.GetPage(path); err != nil {
			s.fail(w, err)
			return
		}
	}
	var slug, title, body string
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		var in struct{ Slug, Title, Body string }
		raw, ok := readBody(w, r)
		if !ok {
			return
		}
		if err := json.Unmarshal([]byte(raw), &in); err != nil {
			http.Error(w, "bad JSON", http.StatusBadRequest)
			return
		}
		slug, title, body = in.Slug, in.Title, in.Body
	} else {
		if !markdownType(r) {
			http.Error(w, "Content-Type must be text/markdown or application/json", http.StatusUnsupportedMediaType)
			return
		}
		var ok bool
		if body, ok = readBody(w, r); !ok {
			return
		}
		slug = r.Header.Get("Slug")
	}
	slug, ok := newPageSlug(slug, title, body)
	if !ok {
		http.Error(w, "a Slug header, or a title in the front matter, is needed to name the new page", http.StatusBadRequest)
		return
	}
	if title == "" {
		title = titleFor(body, slug)
	}
	body, stubs := expandShortLinks(sp, strings.Trim(path+"/"+slug, "/"), body)
	page, _, err := sp.PutPage(strings.Trim(path+"/"+slug, "/"), title, body, refsOf(body), store.Cond{MustNotExist: true, By: s.actor(r)})
	if err != nil {
		s.fail(w, err)
		return
	}
	createStubs(sp, stubs, s.actor(r))
	w.Header().Set("ETag", etagFor(page.Version, reprMD))
	w.Header().Set("Location", s.u(sp.Slug, page.Path))
	w.WriteHeader(http.StatusCreated)
}

func (s *Server) deletePage(w http.ResponseWriter, r *http.Request, sp *store.Space, path string) {
	if path == "" {
		w.Header().Set("Allow", "GET, HEAD, POST, OPTIONS")
		http.Error(w, "cannot delete the space root", http.StatusMethodNotAllowed)
		return
	}
	var ifMatch *int64
	if im := r.Header.Get("If-Match"); im != "" && strings.TrimSpace(im) != "*" {
		v, ok := parseVersion(im)
		if !ok {
			s.fail(w, store.ErrVersion)
			return
		}
		ifMatch = &v
	}
	if err := sp.DeletePage(path, r.URL.Query().Get("recursive") == "true", ifMatch, s.actor(r)); err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// missingPage answers a browser asking for a page that does not exist yet.
func (s *Server) missingPage(w http.ResponseWriter, r *http.Request, sp *store.Space, acc Access, path string) {
	d := s.newData(r, sp, acc, path, "Page not found")
	d.PageURL = s.u(sp.Slug, path)
	d.Crumbs = s.crumbs(sp, path)
	if (acc.Write || acc.Suggest) && r.URL.Query().Has("new") {
		d.Mode = "new"
		s.renderHTML(w, "editor", d)
		return
	}
	s.renderHTMLStatus(w, http.StatusNotFound, "missing", d)
}

// resolver turns the bare image names in a page into library URLs. Saved pages
// use only their own bindings; with fallback (live preview of unsaved text) a
// name the page has not bound yet is looked up in the library.
func (s *Server) resolver(sp *store.Space, bound map[string]*store.AssetInfo, fallback bool) render.Resolver {
	return func(name string, size render.Size) (render.Image, bool) {
		a, ok := bound[name]
		if !ok && fallback {
			if found, err := sp.FindAssetByName(name); err == nil {
				a, ok = found, true
			}
		}
		if !ok {
			return render.Image{}, false
		}
		if a.Mime == "application/pdf" { // an attachment: just where it is
			return render.Image{Src: s.assetURL(sp, a.ID, a.Name)}, true
		}
		return s.pageImage(sp, a, size), true
	}
}

// pageImage chooses what a page shows for an asset: the original, or, for a
// large JPEG or PNG, a smaller copy linked to the original. The copy is 800 px on
// its longest side, or the width or height the page asked for. Width and height
// are those of what is shown, so the browser reserves the right space.
func (s *Server) pageImage(sp *store.Space, a *store.AssetInfo, size render.Size) render.Image {
	full := s.assetURL(sp, a.ID, a.Name)
	dim, n := byte('s'), widthContent
	switch {
	case size.W > 0 && validSize(size.W):
		dim, n = 'w', size.W
	case size.H > 0 && validSize(size.H):
		dim, n = 'h', size.H
	}
	limit := limitFor(a, dim, n)
	// A size that was asked for is the size shown, even when the picture is
	// smaller: the browser enlarges it.
	shown := func() (int, int) {
		switch {
		case dim == 'w' && a.Width > 0 && a.Height > 0:
			return n, max(1, (n*a.Height+a.Width/2)/a.Width)
		case dim == 'h' && a.Width > 0 && a.Height > 0:
			return max(1, (n*a.Width+a.Height/2)/a.Height), n
		}
		return img.Fitted(a.Width, a.Height, limit)
	}
	if scalable(a, limit, minFor(dim, n)) {
		w, h := shown()
		return render.Image{Src: full + "?" + string(dim) + "=" + strconv.Itoa(n), Link: full, Width: w, Height: h}
	}
	if dim != 's' && limit > 0 && a.Width > 0 && a.Height > 0 {
		// A size was asked for but the server makes no copy (a GIF, WebP or SVG, or
		// a small file): the original is shown at that size by the browser.
		w, h := shown()
		return render.Image{Src: full, Width: w, Height: h}
	}
	return render.Image{Src: full, Width: a.Width, Height: a.Height}
}

// printBody renders a page and every page below it, in tree order, as one
// document for the browser's "Save as PDF". The root path covers the space.
func (s *Server) printBody(r *http.Request, sp *store.Space, path string, page *store.Page) (template.HTML, error) {
	tree, err := sp.Tree()
	if err != nil {
		return "", err
	}
	var paths []string
	var walk func(nodes []*store.Node)
	walk = func(nodes []*store.Node) {
		for _, n := range nodes {
			paths = append(paths, n.Path)
			walk(n.Children)
		}
	}
	if path == "" {
		walk(tree)
	} else {
		paths = append(paths, path)
		var find func(nodes []*store.Node) bool
		find = func(nodes []*store.Node) bool {
			for _, n := range nodes {
				if n.Path == path {
					walk(n.Children)
					return true
				}
				if find(n.Children) {
					return true
				}
			}
			return false
		}
		find(tree)
	}
	var b strings.Builder
	for _, p := range paths {
		pg := page
		if p != path || pg == nil {
			if pg, err = sp.GetPage(p); err != nil || pg == nil {
				continue
			}
		}
		bound, err := sp.Bindings(pg.ID)
		if err != nil {
			return "", err
		}
		html, err := s.renderPage(r, sp, pg.Path, pg.Body, bound, false)
		if err != nil {
			return "", err
		}
		b.WriteString(`<section class="printpage">` + html + `</section>`)
	}
	return tmplHTML(b.String()), nil
}
