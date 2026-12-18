// SPDX-License-Identifier: AGPL-3.0-only

package api

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/donutinit/sqsolve/internal/auth"
	"github.com/donutinit/sqsolve/internal/core"
	"github.com/donutinit/sqsolve/internal/drp"
)

// Experimental export of projects and grades (ADR 0019, docs 22 §7).

// SchemaDTO tells the client whether the library's schema was verified.
type SchemaDTO struct {
	Fingerprint string `json:"fingerprint"`
	Verified    bool   `json:"verified"`
	Resolve     string `json:"resolve,omitempty"`
}

// ProjectDTO is a project as listed for export.
type ProjectDTO struct {
	ID       string     `json:"id"`
	Name     string     `json:"name"`
	Path     string     `json:"path"`
	Modified *time.Time `json:"modified,omitempty"`
}

// StillDTO is a gallery still as listed for export.
type StillDTO struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	RecTC   string `json:"rec_tc,omitempty"`
	Width   int    `json:"width"`
	Height  int    `json:"height"`
	Created string `json:"created,omitempty"`
}

// AlbumDTO is a gallery album with its stills.
type AlbumDTO struct {
	ViewID      string     `json:"view_id"`
	Name        string     `json:"name"`
	ProjectID   string     `json:"project_id,omitempty"`
	ProjectName string     `json:"project_name,omitempty"`
	Stills      []StillDTO `json:"stills"`
}

func schemaDTO(s *drp.Session) SchemaDTO {
	return SchemaDTO{Fingerprint: s.Fingerprint, Verified: s.KnownOK, Resolve: s.Known.Resolve}
}

// exportProblem answers an export error: the status comes from err, the
// detail is what this caller may read (core.Service.ExportError, which
// already logs it).
func (a *API) exportProblem(w http.ResponseWriter, r *http.Request, p *auth.Principal, err error) {
	writeProblem(w, r, core.ExportStatus(err), a.A.Svc.ExportError(err, r.URL.Path, p.Can(auth.ActDiagnostics)))
}

func (a *API) openExport(w http.ResponseWriter, r *http.Request, p *auth.Principal) (*core.Library, *drp.Session) {
	l := a.lib(w, r)
	if l == nil {
		return nil, nil
	}
	s, err := a.A.Svc.OpenExport(r.Context(), l)
	if err != nil {
		a.exportProblem(w, r, p, err)
		return nil, nil
	}
	return l, s
}

func (a *API) projects(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	_, s := a.openExport(w, r, p)
	if s == nil {
		return
	}
	defer s.Close(r.Context())
	projects, err := s.Projects(r.Context())
	if err != nil {
		a.exportProblem(w, r, p, err)
		return
	}
	out := make([]ProjectDTO, 0, len(projects))
	for _, pr := range projects {
		d := ProjectDTO{ID: pr.ID, Name: pr.Name, Path: pr.Path}
		if !pr.Modified.IsZero() {
			m := pr.Modified.UTC()
			d.Modified = &m
		}
		out = append(out, d)
	}
	writeJSON(w, 200, map[string]any{"items": out, "schema": schemaDTO(s), "experimental": true})
}

func (a *API) grades(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	_, s := a.openExport(w, r, p)
	if s == nil {
		return
	}
	defer s.Close(r.Context())
	albums, err := s.Albums(r.Context())
	if err != nil {
		a.exportProblem(w, r, p, err)
		return
	}
	out := make([]AlbumDTO, 0, len(albums))
	for _, al := range albums {
		d := AlbumDTO{ViewID: al.ViewID, Name: al.Name, ProjectID: al.ProjectID, ProjectName: al.ProjectName, Stills: []StillDTO{}}
		for _, st := range al.Stills {
			d.Stills = append(d.Stills, StillDTO{ID: st.ID, Label: st.Label, RecTC: st.RecTC, Width: st.Width, Height: st.Height, Created: st.Created})
		}
		out = append(out, d)
	}
	writeJSON(w, 200, map[string]any{"albums": out, "schema": schemaDTO(s), "experimental": true})
}

func (a *API) exportProject(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	a.exportDownload(w, r, p, "project", r.PathValue("pid"))
}

func (a *API) exportStill(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	a.exportDownload(w, r, p, "still", r.PathValue("sid"))
}

func (a *API) exportAlbum(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	a.exportDownload(w, r, p, "album", r.PathValue("vid"))
}

func (a *API) exportDownload(w http.ResponseWriter, r *http.Request, p *auth.Principal, kind, id string) {
	ctx := r.Context()
	l, s := a.openExport(w, r, p)
	if s == nil {
		return
	}
	defer s.Close(ctx)
	// Download closes the session before the body is written (docs 22 §9).
	info, data, err := s.Download(ctx, kind, id)
	if err != nil {
		a.exportProblem(w, r, p, err)
		return
	}
	name := drp.FileName(kind, l.Slug, id, info)
	if err := a.A.Svc.AuditExport(ctx, p.Actor(), l, s, kind, strings.ToLower(id), info); err != nil {
		a.exportProblem(w, r, p, err)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="`+strings.ToLower(id)+`"`)
	w.Header().Set("X-Sqsolve-Name", name)
	w.Header().Set("X-Sqsolve-Experimental", "true")
	if len(info.Notes) > 0 {
		w.Header().Set("X-Sqsolve-Notes", strings.Join(info.Notes, " | "))
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Write(data)
}

// Export from a backup (docs 22 §7).

// backupFor reads the backup the path names: 404 when it does not exist,
// 500 when the catalog cannot be read.
func (a *API) backupFor(w http.ResponseWriter, r *http.Request) *core.Backup {
	b, err := a.A.Svc.Backup(r.Context(), r.PathValue("id"))
	if err != nil {
		problem(w, r, readStatus(err), err)
		return nil
	}
	return b
}

func (a *API) backupExportPrepare(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	b := a.backupFor(w, r)
	if b == nil {
		return
	}
	ws, j, err := a.A.Svc.PrepareBackupExport(r.Context(), p.Actor(), b.ID)
	if err != nil {
		a.exportProblem(w, r, p, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"workspace": ws, "job": j})
}

func (a *API) backupExportClose(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	b := a.backupFor(w, r)
	if b == nil {
		return
	}
	if err := a.A.Svc.CloseBackupExport(r.Context(), p.Actor(), b.ID); err != nil {
		problem(w, r, statusFor(err), err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// backupExportStatus returns the workspace and, when it is ready, the
// projects and albums it holds.
func (a *API) backupExportStatus(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	ctx := r.Context()
	b := a.backupFor(w, r)
	if b == nil {
		return
	}
	ws, err := a.A.Svc.BackupExportWorkspace(ctx, b.ID)
	if err != nil {
		problem(w, r, http.StatusInternalServerError, err)
		return
	}
	out := map[string]any{"workspace": ws, "ready": false, "experimental": true}
	s, _, err := a.A.Svc.OpenBackupExport(ctx, b.ID)
	if err != nil {
		if !errors.Is(err, core.ErrExportNotReady) {
			a.exportProblem(w, r, p, err)
			return
		}
		writeJSON(w, 200, out)
		return
	}
	defer s.Close(ctx)
	projects, err := s.Projects(ctx)
	if err != nil {
		a.exportProblem(w, r, p, err)
		return
	}
	albums, err := s.Albums(ctx)
	if err != nil {
		a.exportProblem(w, r, p, err)
		return
	}
	items := make([]ProjectDTO, 0, len(projects))
	for _, pr := range projects {
		d := ProjectDTO{ID: pr.ID, Name: pr.Name, Path: pr.Path}
		if !pr.Modified.IsZero() {
			m := pr.Modified.UTC()
			d.Modified = &m
		}
		items = append(items, d)
	}
	als := make([]AlbumDTO, 0, len(albums))
	for _, al := range albums {
		d := AlbumDTO{ViewID: al.ViewID, Name: al.Name, ProjectID: al.ProjectID, ProjectName: al.ProjectName, Stills: []StillDTO{}}
		for _, st := range al.Stills {
			d.Stills = append(d.Stills, StillDTO{ID: st.ID, Label: st.Label, RecTC: st.RecTC, Width: st.Width, Height: st.Height, Created: st.Created})
		}
		als = append(als, d)
	}
	out["ready"], out["projects"], out["albums"], out["schema"] = true, items, als, schemaDTO(s)
	writeJSON(w, 200, out)
}

func (a *API) backupExportProject(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	a.backupExportDownload(w, r, p, "project", r.PathValue("pid"))
}

func (a *API) backupExportStill(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	a.backupExportDownload(w, r, p, "still", r.PathValue("sid"))
}

func (a *API) backupExportAlbum(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	a.backupExportDownload(w, r, p, "album", r.PathValue("vid"))
}

func (a *API) backupExportDownload(w http.ResponseWriter, r *http.Request, p *auth.Principal, kind, id string) {
	ctx := r.Context()
	b := a.backupFor(w, r)
	if b == nil {
		return
	}
	s, _, err := a.A.Svc.OpenBackupExport(ctx, b.ID)
	if err != nil {
		a.exportProblem(w, r, p, err)
		return
	}
	defer s.Close(ctx)
	// The library names the file; a backup whose library row is gone is
	// named "backup".
	slug := "backup"
	if l, err := a.A.Svc.Library(ctx, b.LibraryID); err == nil {
		slug = l.Slug
	} else if !errors.Is(err, core.ErrLibraryNotFound) {
		problem(w, r, http.StatusInternalServerError, err)
		return
	}
	// Download closes the session before the body is written (docs 22 §9).
	info, data, err := s.Download(ctx, kind, id)
	if err != nil {
		a.exportProblem(w, r, p, err)
		return
	}
	name := drp.FileName(kind, slug+"_"+b.StartedAt.UTC().Format("20060102T1504"), id, info)
	if err := a.A.Svc.AuditBackupExport(ctx, p.Actor(), b, s, kind, strings.ToLower(id), info); err != nil {
		a.exportProblem(w, r, p, err)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="`+strings.ToLower(id)+`"`)
	w.Header().Set("X-Sqsolve-Name", name)
	w.Header().Set("X-Sqsolve-Experimental", "true")
	if len(info.Notes) > 0 {
		w.Header().Set("X-Sqsolve-Notes", strings.Join(info.Notes, " | "))
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Write(data)
}
