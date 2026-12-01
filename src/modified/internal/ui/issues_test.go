package ui

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	mi "github.com/ha1tch/minty"
	"github.com/ha1tch/seam-ui/internal/auth"
)

// templateOQL decodes the OQL query and answers with the rows resolve(q)
// returns -- a single mock handler that can branch on which query a handler
// under test issued, since every OQL call shares POST /api/v1/oql/query.
func templateOQL(w http.ResponseWriter, r *http.Request, resolve func(q string) []map[string]any) {
	var body struct {
		Query string `json:"query"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	rows := resolve(body.Query)
	if rows == nil {
		rows = []map[string]any{}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status": "completed",
		"data":   rows,
		"stats":  map[string]any{"rows_returned": len(rows)},
	})
}

func pumpFailureTemplateRow() map[string]any {
	return map[string]any{
		"id": float64(5), "key": "pump_failure", "name": "Pump Failure",
		"description": "Pump-specific fields", "version": float64(1), "is_current": float64(1),
		"fields": []any{
			map[string]any{"key": "serial_no", "label": "Serial No", "type": "text", "required": false},
		},
	}
}

// TestIssueCreate_RequiredTitle confirms title validation actually
// blocks a submission missing it, re-rendering with the error rather
// than silently creating an untitled issue.
func TestIssueCreate_RequiredTitle(t *testing.T) {
	server := mockOLU(t, map[string]http.HandlerFunc{})
	defer server.Close()
	h := newHandler(t, server)

	rec := postForm(t, h.IssueCreate, "/issues", url.Values{
		"title":    {""},
		"asset_id": {"7"},
	})
	if rec.Code != http.StatusOK {
		t.Errorf("expected 200 (re-render with error), got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "issues.error.title_required") {
		t.Error("expected the title-required error key in the re-rendered form (test handlers have no i18n wired, so the raw key renders, not translated text)")
	}
	if !strings.Contains(rec.Body.String(), "text-red-600") {
		t.Error("expected the error to render with error styling, not just present as inert text")
	}
}

// TestIssueCreate_WithAsset_LinksCorrectly confirms a real create call
// including asset_id sends it through correctly: the issue FSM
// definition is bootstrapped (or found), a machine instance is created
// for this issue, and state/machine_id are denormalized onto the entity
// alongside priority/severity.
func TestIssueCreate_WithAsset_LinksCorrectly(t *testing.T) {
	var created map[string]any
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v2/fsm/def": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"definitions": []map[string]any{{"id": float64(1), "name": "seam_issue_lifecycle"}}})
		},
		"POST /api/v2/fsm/machine": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1), "state": "reported"})
		},
		"POST /api/v1/issues": func(w http.ResponseWriter, r *http.Request) {
			json.NewDecoder(r.Body).Decode(&created)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1)})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	rec := postForm(t, h.IssueCreate, "/issues", url.Values{
		"title":       {"Conveyor belt making noise"},
		"description": {"Grinding sound on startup"},
		"asset_id":    {"7"},
		"priority":    {"high"},
		"severity":    {"major"},
	})

	assertRedirectsTo(t, rec, "/issues/1")
	if created == nil {
		t.Fatal("xolu.Create for issues was never called")
	}
	if created["state"] != "reported" {
		t.Errorf("expected state to be 'reported' (machine initial), got %v", created["state"])
	}
	if created["machine_id"] != 1.0 {
		t.Errorf("expected machine_id=1, got %v", created["machine_id"])
	}
	if created["priority"] != "high" {
		t.Errorf("expected priority to be 'high', got %v", created["priority"])
	}
	if created["severity"] != "major" {
		t.Errorf("expected severity to be 'major', got %v", created["severity"])
	}
	if created["asset_id"] != 7.0 {
		t.Errorf("expected asset_id=7, got %v", created["asset_id"])
	}
}

// TestIssueCreate_WithoutAsset_RequiresAsset confirms an issue cannot be
// created without a linked asset. The form re-renders with the asset-required
// error and no issue is persisted.
func TestIssueCreate_WithoutAsset_RequiresAsset(t *testing.T) {
	var created bool
	server := mockOLU(t, map[string]http.HandlerFunc{
		"POST /api/v1/issues": func(w http.ResponseWriter, r *http.Request) {
			created = true
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]any{"id": float64(2)})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	rec := postForm(t, h.IssueCreate, "/issues", url.Values{
		"title":    {"General question, not asset-specific"},
		"asset_id": {""},
	})

	if rec.Code != http.StatusOK {
		t.Errorf("expected 200 (re-render with error), got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "issues.error.asset_required") {
		t.Error("expected the asset-required error key in the re-rendered form")
	}
	if created {
		t.Error("expected no issue to be created when asset_id is missing")
	}
}

// TestIssueCreate_CapturesReportedBy confirms the authenticated session user
// is stored as reported_by on the created issue -- the write half of the card.
func TestIssueCreate_CapturesReportedBy(t *testing.T) {
	var created map[string]any
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v2/fsm/def": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"definitions": []map[string]any{{"id": float64(1), "name": "seam_issue_lifecycle"}}})
		},
		"POST /api/v2/fsm/machine": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1), "state": "reported"})
		},
		"POST /api/v1/issues": func(w http.ResponseWriter, r *http.Request) {
			json.NewDecoder(r.Body).Decode(&created)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1)})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	form := url.Values{"title": {"Leaking valve"}, "asset_id": {"7"}}
	req := httptest.NewRequest("POST", "/issues", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req = req.WithContext(auth.ContextWithClaims(req.Context(),
		&auth.Claims{UserID: 42, TenantID: 1, Role: "manager"}))
	rec := httptest.NewRecorder()
	h.IssueCreate(rec, req)

	assertRedirectsTo(t, rec, "/issues/1")
	if created == nil {
		t.Fatal("xolu.Create for issues was never called")
	}
	if created["reported_by"] != 42.0 {
		t.Errorf("expected reported_by=42 (session user), got %v", created["reported_by"])
	}
}

// TestIssueCreate_WithoutUser_OmitsReportedBy confirms that with no session
// user (and DevMode off) no reported_by key is written at all.
func TestIssueCreate_WithoutUser_OmitsReportedBy(t *testing.T) {
	var created map[string]any
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v2/fsm/def": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"definitions": []map[string]any{{"id": float64(1), "name": "seam_issue_lifecycle"}}})
		},
		"POST /api/v2/fsm/machine": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1), "state": "reported"})
		},
		"POST /api/v1/issues": func(w http.ResponseWriter, r *http.Request) {
			json.NewDecoder(r.Body).Decode(&created)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1)})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	rec := postForm(t, h.IssueCreate, "/issues", url.Values{
		"title":    {"No session"},
		"asset_id": {"7"},
	})
	assertRedirectsTo(t, rec, "/issues/1")
	if _, ok := created["reported_by"]; ok {
		t.Errorf("expected no reported_by key when there is no session user, got %v", created["reported_by"])
	}
}

// TestIssueStart_ReportedToInProgress confirms /issues/{id}/start walks
// the issue's FSM machine with input "start", then denormalizes the new
// state onto the entity.
func TestIssueStart_ReportedToInProgress(t *testing.T) {
	var patchedState string
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1), "state": "reported", "machine_id": float64(1)})
		},
		"POST /api/v2/fsm/machine/1/walk": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"previous": "reported", "current": "in_progress", "terminal": false})
		},
		"PATCH /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			patchedState = toString(body["state"])
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1)})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	req := httptest.NewRequest("POST", "/issues/1/start", nil)
	req.SetPathValue("id", "1")
	req = req.WithContext(auth.ContextWithClaims(req.Context(),
		&auth.Claims{UserID: 42, TenantID: 1, Role: "operator"}))
	rec := httptest.NewRecorder()
	h.IssueStart(rec, req)
	assertRedirectsTo(t, rec, "/issues/1")
	if patchedState != "in_progress" {
		t.Errorf("expected state to be 'in_progress', got %q", patchedState)
	}
}

// TestIssueResolve_InProgressToResolved confirms /issues/{id}/resolve walks
// the issue's FSM machine with the "resolve" input and denormalizes the new
// state onto the entity. The walk input is captured and asserted.
func TestIssueResolve_InProgressToResolved(t *testing.T) {
	var walkInput string
	var patchedState string
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1), "state": "in_progress", "machine_id": float64(1)})
		},
		"POST /api/v2/fsm/machine/1/walk": func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Input string `json:"input"`
			}
			json.NewDecoder(r.Body).Decode(&body)
			walkInput = body.Input
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"previous": "in_progress", "current": "resolved", "terminal": false})
		},
		"PATCH /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			patchedState = toString(body["state"])
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1)})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	req := httptest.NewRequest("POST", "/issues/1/resolve", nil)
	req.SetPathValue("id", "1")
	req = req.WithContext(auth.ContextWithClaims(req.Context(),
		&auth.Claims{UserID: 42, TenantID: 1, Role: "operator"}))
	rec := httptest.NewRecorder()
	h.IssueResolve(rec, req)

	assertRedirectsTo(t, rec, "/issues/1")
	if walkInput != "resolve" {
		t.Errorf("expected walk input 'resolve', got %q", walkInput)
	}
	if patchedState != "resolved" {
		t.Errorf("expected state to be 'resolved', got %q", patchedState)
	}
}

// TestIssueClose_ResolvedToClosed confirms /issues/{id}/close walks the
// issue's FSM machine with the "close" input and denormalizes the resulting
// terminal state onto the entity. The walk input is captured and asserted,
// so a wrong transition name fails the test instead of passing silently.
func TestIssueClose_ResolvedToClosed(t *testing.T) {
	var walkInput string
	var patchedState string
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1), "state": "resolved", "machine_id": float64(1)})
		},
		"POST /api/v2/fsm/machine/1/walk": func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Input string `json:"input"`
			}
			json.NewDecoder(r.Body).Decode(&body)
			walkInput = body.Input
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"previous": "resolved", "current": "closed", "terminal": true})
		},
		"PATCH /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			patchedState = toString(body["state"])
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1)})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	req := httptest.NewRequest("POST", "/issues/1/close", nil)
	req.SetPathValue("id", "1")
	req = req.WithContext(auth.ContextWithClaims(req.Context(),
		&auth.Claims{UserID: 42, TenantID: 1, Role: "operator"}))
	rec := httptest.NewRecorder()
	h.IssueClose(rec, req)

	assertRedirectsTo(t, rec, "/issues/1")
	if walkInput != "close" {
		t.Errorf("expected walk input 'close', got %q", walkInput)
	}
	if patchedState != "closed" {
		t.Errorf("expected state to be 'closed', got %q", patchedState)
	}
}

// TestIssueDetail_ResolvesLinkedAssetName confirms the detail page
// correctly resolves and shows the linked asset's name, not just its
// raw ID.
func TestIssueDetail_ResolvesLinkedAssetName(t *testing.T) {
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{
				"id": float64(1), "title": "Test Issue", "status": "open", "asset_id": float64(9),
			})
		},
		"GET /api/v1/assets/9": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(9), "name": "Excavadora CAT 320"})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	req := httptest.NewRequest("GET", "/issues/1", nil)
	req.SetPathValue("id", "1")
	rec := httptest.NewRecorder()
	h.IssueDetail(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "Excavadora CAT 320") {
		t.Error("expected the linked asset's real name to appear on the detail page")
	}
}

// TestIssueDetail_ShowsReporterName confirms the detail page resolves the
// stored reported_by id to the user's name -- the read half of the card.
func TestIssueDetail_ShowsReporterName(t *testing.T) {
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{
				"id": float64(1), "title": "Test Issue", "state": "reported",
				"machine_id": float64(1), "reported_by": float64(42),
			})
		},
		"GET /api/v1/users/42": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(42), "name": "Horacio Lopez"})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	req := httptest.NewRequest("GET", "/issues/1", nil)
	req.SetPathValue("id", "1")
	rec := httptest.NewRecorder()
	h.IssueDetail(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "Horacio Lopez") {
		t.Error("expected the reporter's resolved name to appear on the detail page")
	}
}

// TestIssueCreate_WithAssignedTemplate_StoresFormData confirms that when the
// selected asset's type has a template assigned, its custom fields are
// collected from the POST and frozen onto the issue alongside template_id.
func TestIssueCreate_WithAssignedTemplate_StoresFormData(t *testing.T) {
	var created map[string]any
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v1/assets/7": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(7), "name": "Pump 1", "type_id": float64(3)})
		},
		"POST /api/v1/oql/query": func(w http.ResponseWriter, r *http.Request) {
			templateOQL(w, r, func(q string) []map[string]any {
				switch {
				case strings.Contains(q, "issue_template_assignments"):
					return []map[string]any{{"template_key": "pump_failure"}}
				case strings.Contains(q, "FROM issue_templates"):
					return []map[string]any{pumpFailureTemplateRow()}
				}
				return nil
			})
		},
		"GET /api/v2/fsm/def": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"definitions": []map[string]any{{"id": float64(1), "name": "seam_issue_lifecycle"}}})
		},
		"POST /api/v2/fsm/machine": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1), "state": "reported"})
		},
		"POST /api/v1/issues": func(w http.ResponseWriter, r *http.Request) {
			json.NewDecoder(r.Body).Decode(&created)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1)})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	rec := postForm(t, h.IssueCreate, "/issues", url.Values{
		"title":     {"Pump making noise"},
		"asset_id":  {"7"},
		"serial_no": {"SN-123"},
	})

	assertRedirectsTo(t, rec, "/issues/1")
	if created == nil {
		t.Fatal("xolu.Create for issues was never called")
	}
	if created["template_id"] != 5.0 {
		t.Errorf("expected template_id=5 (current version), got %v", created["template_id"])
	}
	fd, ok := created["form_data"].(map[string]any)
	if !ok {
		t.Fatalf("expected form_data map on the created issue, got %v", created["form_data"])
	}
	if fd["serial_no"] != "SN-123" {
		t.Errorf("expected form_data.serial_no='SN-123', got %v", fd["serial_no"])
	}
}

// TestIssueCreate_MissingRequiredTemplateField confirms a required custom
// field blocks creation and re-renders with the field block (and error)
// present, rather than silently creating an issue.
func TestIssueCreate_MissingRequiredTemplateField(t *testing.T) {
	created := false
	row := pumpFailureTemplateRow()
	row["fields"] = []any{map[string]any{"key": "serial_no", "label": "Serial No", "type": "text", "required": true}}
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v1/assets/7": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(7), "type_id": float64(3)})
		},
		"POST /api/v1/oql/query": func(w http.ResponseWriter, r *http.Request) {
			templateOQL(w, r, func(q string) []map[string]any {
				switch {
				case strings.Contains(q, "issue_template_assignments"):
					return []map[string]any{{"template_key": "pump_failure"}}
				case strings.Contains(q, "FROM issue_templates"):
					return []map[string]any{row}
				}
				return nil
			})
		},
		"POST /api/v1/issues": func(w http.ResponseWriter, r *http.Request) {
			created = true
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	rec := postForm(t, h.IssueCreate, "/issues", url.Values{
		"title":    {"Pump making noise"},
		"asset_id": {"7"},
	})
	if rec.Code != http.StatusOK {
		t.Errorf("expected 200 (re-render), got %d", rec.Code)
	}
	if created {
		t.Error("expected no issue to be created when a required template field is missing")
	}
	if !strings.Contains(rec.Body.String(), "serial_no") {
		t.Error("expected the template field block to be re-rendered with the resolved template fields")
	}
}

// TestIssueTemplateFields_Partial confirms the HTMX partial resolves the
// assigned template for an asset and renders its field inputs.
func TestIssueTemplateFields_Partial(t *testing.T) {
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v1/assets/7": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(7), "type_id": float64(3)})
		},
		"POST /api/v1/oql/query": func(w http.ResponseWriter, r *http.Request) {
			templateOQL(w, r, func(q string) []map[string]any {
				switch {
				case strings.Contains(q, "issue_template_assignments"):
					return []map[string]any{{"template_key": "pump_failure"}}
				case strings.Contains(q, "FROM issue_templates"):
					return []map[string]any{pumpFailureTemplateRow()}
				}
				return nil
			})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	req := httptest.NewRequest("GET", "/issue-templates/fields?asset_id=7", nil)
	rec := httptest.NewRecorder()
	h.IssueTemplateFields(rec, req)

	body := rec.Body.String()
	if !strings.Contains(body, `name="serial_no"`) {
		t.Errorf("expected the template field input in the partial, got: %s", body)
	}
	if !strings.Contains(body, "Serial No") {
		t.Errorf("expected the field label in the partial, got: %s", body)
	}
}

// TestIssueTemplateCreate_CreatesVersionOne confirms a new template is
// stored with a slugged key, version 1, and the collected row fields.
func TestIssueTemplateCreate_CreatesVersionOne(t *testing.T) {
	var created map[string]any
	server := mockOLU(t, map[string]http.HandlerFunc{
		"POST /api/v1/oql/query": func(w http.ResponseWriter, r *http.Request) {
			templateOQL(w, r, func(q string) []map[string]any { return nil })
		},
		"POST /api/v1/issue_templates": func(w http.ResponseWriter, r *http.Request) {
			json.NewDecoder(r.Body).Decode(&created)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1)})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	rec := postForm(t, h.IssueTemplateCreate, "/issue-templates", url.Values{
		"name":                 {"Pump Failure"},
		"tpl_field_key[]":      {"serial_no"},
		"tpl_field_label[]":    {"Serial No"},
		"tpl_field_type[]":     {"text"},
		"tpl_field_idx[]":      {"0"},
		"tpl_field_required_0": {"1"},
	})

	assertRedirectsTo(t, rec, "/issue-templates")
	if created == nil {
		t.Fatal("xolu.Create for issue_templates was never called")
	}
	if created["key"] != "pump_failure" {
		t.Errorf("expected key 'pump_failure', got %v", created["key"])
	}
	if created["version"] != 1.0 {
		t.Errorf("expected version 1, got %v", created["version"])
	}
	fields, ok := created["fields"].([]any)
	if !ok || len(fields) != 1 {
		t.Fatalf("expected one stored field, got %v", created["fields"])
	}
	f := fields[0].(map[string]any)
	if f["key"] != "serial_no" || f["required"] != true {
		t.Errorf("expected stored field key=serial_no required=true, got %v", f)
	}
}

// TestIssueTemplateUpdate_CreatesNewVersion confirms editing writes version
// N+1 as current and demotes the previous version.
func TestIssueTemplateUpdate_CreatesNewVersion(t *testing.T) {
	var created, patched map[string]any
	server := mockOLU(t, map[string]http.HandlerFunc{
		"POST /api/v1/oql/query": func(w http.ResponseWriter, r *http.Request) {
			templateOQL(w, r, func(q string) []map[string]any {
				if strings.Contains(q, "FROM issue_templates") {
					row := pumpFailureTemplateRow()
					row["id"] = float64(10)
					row["version"] = float64(2)
					return []map[string]any{row}
				}
				return nil
			})
		},
		"POST /api/v1/issue_templates": func(w http.ResponseWriter, r *http.Request) {
			json.NewDecoder(r.Body).Decode(&created)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]any{"id": float64(11)})
		},
		"PATCH /api/v1/issue_templates/10": func(w http.ResponseWriter, r *http.Request) {
			json.NewDecoder(r.Body).Decode(&patched)
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(10)})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	form := url.Values{
		"name":              {"Pump Failure"},
		"tpl_field_key[]":   {"serial_no"},
		"tpl_field_label[]": {"Serial No"},
		"tpl_field_type[]":  {"text"},
		"tpl_field_idx[]":   {"0"},
	}
	req := httptest.NewRequest("POST", "/issue-templates/pump_failure/edit", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetPathValue("key", "pump_failure")
	rec := httptest.NewRecorder()
	h.IssueTemplateUpdate(rec, req)

	assertRedirectsTo(t, rec, "/issue-templates/pump_failure")
	if created["version"] != 3.0 {
		t.Errorf("expected new version 3, got %v", created["version"])
	}
	if patched["is_current"] != 0.0 {
		t.Errorf("expected previous version demoted (is_current=0), got %v", patched["is_current"])
	}
}

// TestSLAMinutesToValueUnit confirms the stored minutes are shown back in the
// largest exact unit, and that value+unit round-trips through
// slaMinutesFromValueUnit -- so what the form preloads on edit saves back as
// the same number of minutes.
func TestSLAMinutesToValueUnit(t *testing.T) {
	cases := []struct {
		minutes int64
		value   int64
		unit    string
	}{
		{0, 0, "hours"},
		{-5, 0, "hours"},
		{37, 37, "minutes"},
		{90, 90, "minutes"},
		{60, 1, "hours"},
		{240, 4, "hours"},
		{1440, 1, "days"},
		{4320, 3, "days"},
		{10080, 1, "weeks"},
		{20160, 2, "weeks"},
	}
	for _, c := range cases {
		v, u := slaMinutesToValueUnit(c.minutes)
		if v != c.value || u != c.unit {
			t.Errorf("slaMinutesToValueUnit(%d) = (%d, %q), want (%d, %q)", c.minutes, v, u, c.value, c.unit)
		}
		if c.minutes > 0 {
			if back := slaMinutesFromValueUnit(v, u); back != c.minutes {
				t.Errorf("round trip of %d minutes came back as %d", c.minutes, back)
			}
		}
	}
}

// TestParseSLAConfigFromForm confirms the SLA table is read from the posted
// strings. The values arrive as text, which toInt64 silently turned into 0
// (so no SLA was ever saved); blank, zero and non-numeric rows are omitted.
func TestParseSLAConfigFromForm(t *testing.T) {
	form := url.Values{
		"sla_res_value_critical": {"4"},
		"sla_res_unit_critical":  {"hours"},
		"sla_res_value_high":     {" 2 "},
		"sla_res_unit_high":      {"days"},
		"sla_fr_value_critical":  {"30"},
		"sla_fr_unit_critical":   {"minutes"},
		"sla_fr_value_medium":    {"1"},
		"sla_fr_unit_medium":     {"weeks"},
		"sla_res_value_medium":   {""},
		"sla_res_value_low":      {"0"},
		"sla_fr_value_low":       {"abc"},
	}
	req := httptest.NewRequest("POST", "/issue-templates", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	cfg := parseSLAConfigFromForm(req)

	wantRes := map[string]int64{"critical": 240, "high": 2880}
	wantFR := map[string]int64{"critical": 30, "medium": 10080}
	if len(cfg["resolution"]) != len(wantRes) {
		t.Errorf("resolution = %v, want %v", cfg["resolution"], wantRes)
	}
	for p, m := range wantRes {
		if cfg["resolution"][p] != m {
			t.Errorf("resolution[%s] = %d, want %d", p, cfg["resolution"][p], m)
		}
	}
	if len(cfg["first_response"]) != len(wantFR) {
		t.Errorf("first_response = %v, want %v", cfg["first_response"], wantFR)
	}
	for p, m := range wantFR {
		if cfg["first_response"][p] != m {
			t.Errorf("first_response[%s] = %d, want %d", p, cfg["first_response"][p], m)
		}
	}
}

// TestIssueTemplateCreate_StoresSLAConfig confirms the SLA typed on the new
// template form reaches xolu as sla_config (minutes), and that a template
// with no SLA stored leaves the key out so the defaults apply.
func TestIssueTemplateCreate_StoresSLAConfig(t *testing.T) {
	var created map[string]any
	server := mockOLU(t, map[string]http.HandlerFunc{
		"POST /api/v1/oql/query": func(w http.ResponseWriter, r *http.Request) {
			templateOQL(w, r, func(q string) []map[string]any { return nil })
		},
		"POST /api/v1/issue_templates": func(w http.ResponseWriter, r *http.Request) {
			created = nil
			json.NewDecoder(r.Body).Decode(&created)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1)})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	rec := postForm(t, h.IssueTemplateCreate, "/issue-templates", url.Values{
		"name":                   {"Pump Failure"},
		"sla_res_value_critical": {"4"},
		"sla_res_unit_critical":  {"hours"},
		"sla_fr_value_critical":  {"30"},
		"sla_fr_unit_critical":   {"minutes"},
	})
	assertRedirectsTo(t, rec, "/issue-templates")
	cfg, ok := created["sla_config"].(map[string]any)
	if !ok {
		t.Fatalf("expected sla_config on the stored template, got %v", created["sla_config"])
	}
	if res, _ := cfg["resolution"].(map[string]any); res["critical"] != 240.0 {
		t.Errorf("expected resolution.critical=240 minutes, got %v", cfg["resolution"])
	}
	if fr, _ := cfg["first_response"].(map[string]any); fr["critical"] != 30.0 {
		t.Errorf("expected first_response.critical=30 minutes, got %v", cfg["first_response"])
	}

	rec = postForm(t, h.IssueTemplateCreate, "/issue-templates", url.Values{"name": {"Plain"}})
	assertRedirectsTo(t, rec, "/issue-templates")
	if _, has := created["sla_config"]; has {
		t.Errorf("expected no sla_config when no SLA was typed, got %v", created["sla_config"])
	}
}

// TestIssueTemplateUpdate_StoresSLAConfig confirms the SLA typed on the edit
// form is written on the new version.
func TestIssueTemplateUpdate_StoresSLAConfig(t *testing.T) {
	var created map[string]any
	server := mockOLU(t, map[string]http.HandlerFunc{
		"POST /api/v1/oql/query": func(w http.ResponseWriter, r *http.Request) {
			templateOQL(w, r, func(q string) []map[string]any {
				if strings.Contains(q, "FROM issue_templates") {
					return []map[string]any{pumpFailureTemplateRow()}
				}
				return nil
			})
		},
		"POST /api/v1/issue_templates": func(w http.ResponseWriter, r *http.Request) {
			json.NewDecoder(r.Body).Decode(&created)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]any{"id": float64(11)})
		},
		"PATCH /api/v1/issue_templates/5": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(5)})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	form := url.Values{
		"name":                  {"Pump Failure"},
		"sla_res_value_high":    {"2"},
		"sla_res_unit_high":     {"days"},
		"sla_fr_value_critical": {"15"},
		"sla_fr_unit_critical":  {"minutes"},
	}
	req := httptest.NewRequest("POST", "/issue-templates/pump_failure/edit", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetPathValue("key", "pump_failure")
	rec := httptest.NewRecorder()
	h.IssueTemplateUpdate(rec, req)

	assertRedirectsTo(t, rec, "/issue-templates/pump_failure")
	cfg, ok := created["sla_config"].(map[string]any)
	if !ok {
		t.Fatalf("expected sla_config on the new version, got %v", created["sla_config"])
	}
	if res, _ := cfg["resolution"].(map[string]any); res["high"] != 2880.0 {
		t.Errorf("expected resolution.high=2880 minutes, got %v", cfg["resolution"])
	}
	if fr, _ := cfg["first_response"].(map[string]any); fr["critical"] != 15.0 {
		t.Errorf("expected first_response.critical=15 minutes, got %v", cfg["first_response"])
	}
}

// TestIssueTemplateEdit_PreloadsSLA confirms the edit form is filled with the
// stored SLA (value and unit). Left empty, saving any edit wrote a new
// version with no SLA, silently dropping the one already configured.
func TestIssueTemplateEdit_PreloadsSLA(t *testing.T) {
	row := pumpFailureTemplateRow()
	row["sla_config"] = map[string]any{
		"resolution":     map[string]any{"critical": float64(240), "high": float64(2880)},
		"first_response": map[string]any{"critical": float64(37)},
	}
	server := mockOLU(t, map[string]http.HandlerFunc{
		"POST /api/v1/oql/query": func(w http.ResponseWriter, r *http.Request) {
			templateOQL(w, r, func(q string) []map[string]any {
				if strings.Contains(q, "FROM issue_templates") {
					return []map[string]any{row}
				}
				return nil
			})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	req := httptest.NewRequest("GET", "/issue-templates/pump_failure/edit", nil)
	req.SetPathValue("key", "pump_failure")
	rec := httptest.NewRecorder()
	h.IssueTemplateEdit(rec, req)
	body := rec.Body.String()

	// Look at the whole <input>/<select> element, so the check does not
	// depend on the order the builder writes its attributes in.
	input := func(name, value string) bool {
		el := regexp.MustCompile(`<input[^>]*name="` + name + `"[^>]*>`).FindString(body)
		return strings.Contains(el, `value="`+value+`"`)
	}
	selected := func(name, unit string) bool {
		sel := regexp.MustCompile(`(?s)<select[^>]*name="` + name + `".*?</select>`).FindString(body)
		opt := regexp.MustCompile(`<option[^>]*(selected="[^"]*"[^>]*value="` + unit + `"|value="` + unit + `"[^>]*selected)`)
		return opt.MatchString(sel)
	}
	if !input("sla_res_value_critical", "4") || !selected("sla_res_unit_critical", "hours") {
		t.Errorf("expected resolution/critical preloaded as 4 hours, got: %s", body)
	}
	if !input("sla_res_value_high", "2") || !selected("sla_res_unit_high", "days") {
		t.Errorf("expected resolution/high preloaded as 2 days, got: %s", body)
	}
	if !input("sla_fr_value_critical", "37") || !selected("sla_fr_unit_critical", "minutes") {
		t.Errorf("expected first_response/critical preloaded as 37 minutes, got: %s", body)
	}
}

// TestIssueCreate_UsesTemplateSLA confirms the SLA configured on the asset
// type's template is what stamps the issue's deadline (here 90 minutes for a
// critical issue, instead of the 4 hours the defaults would give).
func TestIssueCreate_UsesTemplateSLA(t *testing.T) {
	var created map[string]any
	tplRow := pumpFailureTemplateRow()
	tplRow["sla_config"] = map[string]any{
		"resolution":     map[string]any{"critical": float64(90)},
		"first_response": map[string]any{"critical": float64(10)},
	}
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v1/assets/7": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(7), "name": "Pump 1", "type_id": float64(3), "criticality": "Alta"})
		},
		"POST /api/v1/oql/query": func(w http.ResponseWriter, r *http.Request) {
			templateOQL(w, r, func(q string) []map[string]any {
				switch {
				case strings.Contains(q, "issue_template_assignments"):
					return []map[string]any{{"template_key": "pump_failure"}}
				case strings.Contains(q, "FROM issue_templates"):
					return []map[string]any{tplRow}
				}
				return nil
			})
		},
		"GET /api/v2/fsm/def": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"definitions": []map[string]any{{"id": float64(1), "name": "seam_issue_lifecycle"}}})
		},
		"POST /api/v2/fsm/machine": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1), "state": "reported"})
		},
		"POST /api/v1/issues": func(w http.ResponseWriter, r *http.Request) {
			json.NewDecoder(r.Body).Decode(&created)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1)})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	rec := postForm(t, h.IssueCreate, "/issues", url.Values{
		"title":    {"Pump making noise"},
		"asset_id": {"7"},
		"priority": {"critical"},
	})
	assertRedirectsTo(t, rec, "/issues/1")

	createdAt, err := time.Parse(time.RFC3339, toString(created["created_at"]))
	if err != nil {
		t.Fatalf("created_at is not RFC3339: %v", created["created_at"])
	}
	resDeadline, err := time.Parse(time.RFC3339, toString(created["sla_resolution_deadline"]))
	if err != nil {
		t.Fatalf("sla_resolution_deadline is not RFC3339: %v", created["sla_resolution_deadline"])
	}
	if d := resDeadline.Sub(createdAt); d != 90*time.Minute {
		t.Errorf("expected the template's 90 minute resolution SLA, got %v", d)
	}
	frDeadline, err := time.Parse(time.RFC3339, toString(created["sla_first_response_deadline"]))
	if err != nil {
		t.Fatalf("sla_first_response_deadline is not RFC3339: %v", created["sla_first_response_deadline"])
	}
	if d := frDeadline.Sub(createdAt); d != 10*time.Minute {
		t.Errorf("expected the template's 10 minute first-response SLA, got %v", d)
	}
}

// TestIssueTemplateAssign_UpsertsAndClears confirms a checked type gets a new
// assignment and an unchecked type previously on this template is cleared.
func TestIssueTemplateAssign_UpsertsAndClears(t *testing.T) {
	var createdAssign map[string]any
	cleared := false
	server := mockOLU(t, map[string]http.HandlerFunc{
		"POST /api/v1/oql/query": func(w http.ResponseWriter, r *http.Request) {
			templateOQL(w, r, func(q string) []map[string]any {
				switch {
				case strings.Contains(q, "FROM asset_types"):
					return []map[string]any{{"id": float64(1), "name": "Pump"}, {"id": float64(2), "name": "Motor"}}
				case strings.Contains(q, "FROM issue_template_assignments") && !strings.Contains(q, "WHERE asset_type_id"):
					return []map[string]any{{"id": float64(9), "asset_type_id": float64(2), "template_key": "pump_failure"}}
				case strings.Contains(q, "FROM issue_template_assignments"):
					return []map[string]any{{"id": float64(9)}}
				case strings.Contains(q, "FROM issue_templates"):
					return []map[string]any{pumpFailureTemplateRow()}
				}
				return nil
			})
		},
		"POST /api/v1/issue_template_assignments": func(w http.ResponseWriter, r *http.Request) {
			json.NewDecoder(r.Body).Decode(&createdAssign)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]any{"id": float64(20)})
		},
		"DELETE /api/v1/issue_template_assignments/9": func(w http.ResponseWriter, r *http.Request) {
			cleared = true
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"message": "deleted"})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	form := url.Values{"asset_type_1": {"1"}}
	req := httptest.NewRequest("POST", "/issue-templates/pump_failure/assign", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetPathValue("key", "pump_failure")
	rec := httptest.NewRecorder()
	h.IssueTemplateAssign(rec, req)

	assertRedirectsTo(t, rec, "/issue-templates/pump_failure")
	if createdAssign == nil {
		t.Fatal("expected a new assignment for the checked asset type")
	}
	if createdAssign["asset_type_id"] != 1.0 || createdAssign["template_key"] != "pump_failure" {
		t.Errorf("unexpected assignment: %v", createdAssign)
	}
	if !cleared {
		t.Error("expected the unchecked type's previous assignment to this template to be deleted")
	}
}

// TestIssueTemplatePages_Render exercises every template page through the
// real builder so a broken mi API call fails here rather than at runtime.
func TestIssueTemplatePages_Render(t *testing.T) {
	tf := func(key string, args ...any) string { return key }
	pages := map[string]mi.H{
		"list": IssueTemplatesListPage(IssueTemplatesListData{
			Templates: []IssueTemplate{{Key: "pump_failure", Name: "Pump Failure", Version: 1}},
		}, tf),
		"new": IssueTemplateFormPage(IssueTemplateFormData{FieldTypes: templateFieldTypes()}, tf),
		"edit": IssueTemplateFormPage(IssueTemplateFormData{
			IsEdit: true, Key: "pump_failure", Name: "Pump",
			Fields: []TemplateField{{Key: "serial_no", Label: "Serial No", Type: "text", Required: true}},
		}, tf),
		"detail": IssueTemplateDetailPage(IssueTemplateDetailData{
			Key: "pump_failure", Name: "Pump", Version: 1,
			Fields:     []TemplateField{{Key: "serial_no", Label: "Serial No", Type: "text"}},
			Versions:   []IssueTemplate{{Version: 1, IsCurrent: true}},
			AssetTypes: []TemplateAssetType{{ID: 1, Name: "Pump"}},
			Assigned:   map[int64]string{1: "pump_failure"},
		}, tf),
	}
	for name, page := range pages {
		var buf bytes.Buffer
		if err := page(&mi.Builder{}).Render(&buf); err != nil {
			t.Errorf("%s page render failed: %v", name, err)
		}
		if buf.Len() == 0 {
			t.Errorf("%s page rendered empty", name)
		}
	}
}

// TestIssueTemplateRoutes_Register mounts the issue routes on a fresh mux.
// Go 1.22 ServeMux panics on conflicting patterns at registration time, so
// this guards the literal-vs-wildcard shapes (/issue-templates vs
// /issue-templates/{key}) against a future edit.
func TestIssueTemplateRoutes_Register(t *testing.T) {
	router, _ := buildRoutingTestRouter(t, true, true)
	mux := http.NewServeMux()
	router.MountIssuesRoutes(mux)
}

// TestIssueCreate_BootstrapsEightStateFSMDefinition confirms the lazy
// bootstrap creates seam_issue_lifecycle with the full 8-state lifecycle
// (iteration 1): 3 terminal states and the 8 named transitions, not a
// reduced slice.
func TestIssueCreate_BootstrapsEightStateFSMDefinition(t *testing.T) {
	var spec map[string]any
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v2/fsm/def": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"definitions": []map[string]any{}})
		},
		"POST /api/v2/fsm/def": func(w http.ResponseWriter, r *http.Request) {
			json.NewDecoder(r.Body).Decode(&spec)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1), "name": "seam_issue_lifecycle"})
		},
		"POST /api/v2/fsm/machine": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1), "state": "reported"})
		},
		"POST /api/v1/issues": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1)})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	rec := postForm(t, h.IssueCreate, "/issues", url.Values{
		"title":    {"Bootstraps the FSM"},
		"asset_id": {"7"},
	})
	assertRedirectsTo(t, rec, "/issues/1")

	if spec == nil {
		t.Fatal("expected the FSM definition to be created when none exists")
	}
	if spec["name"] != "seam_issue_lifecycle" || spec["initial"] != "reported" || spec["determinism"] != "firstmatch" {
		t.Fatalf("unexpected spec header: name=%v initial=%v determinism=%v", spec["name"], spec["initial"], spec["determinism"])
	}
	states, ok := spec["states"].(map[string]any)
	if !ok || len(states) != 8 {
		t.Fatalf("expected 8 states, got %v", spec["states"])
	}
	for _, terminal := range []string{"closed", "rejected", "duplicate"} {
		st, ok := states[terminal].(map[string]any)
		if !ok || st["terminal"] != true {
			t.Errorf("expected %q to be terminal, got %v", terminal, states[terminal])
		}
	}
	transitions, ok := spec["transitions"].([]any)
	if !ok {
		t.Fatalf("expected a transitions array, got %v", spec["transitions"])
	}
	inputs := map[string]bool{}
	for _, tr := range transitions {
		if m, ok := tr.(map[string]any); ok {
			inputs[toString(m["input"])] = true
		}
	}
	for _, in := range []string{"triage", "start", "hold", "resume", "resolve", "close", "reject", "merge"} {
		if !inputs[in] {
			t.Errorf("expected transition input %q in the spec", in)
		}
	}
}

// TestIssuesList_FiltersByState confirms a whitelisted ?state= filter is
// pushed into the list OQL as a WHERE clause, with the counts query kept
// separate.
func TestIssuesList_FiltersByState(t *testing.T) {
	var listQuery string
	server := mockOLU(t, map[string]http.HandlerFunc{
		"POST /api/v1/oql/query": func(w http.ResponseWriter, r *http.Request) {
			templateOQL(w, r, func(q string) []map[string]any {
				if strings.Contains(q, "GROUP BY state") {
					return []map[string]any{
						{"state": "in_progress", "c": float64(2)},
						{"state": "reported", "c": float64(1)},
					}
				}
				// Only the page query is remembered: the count and grouping
				// lookups also read "FROM issues" and would overwrite it.
				if strings.Contains(q, "FETCH NEXT") {
					listQuery = q
				}
				return []map[string]any{
					{"id": float64(3), "title": "Belt slipping", "state": "in_progress"},
					{"id": float64(2), "title": "Motor hot", "state": "in_progress"},
				}
			})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	req := httptest.NewRequest("GET", "/issues?state=in_progress", nil)
	rec := httptest.NewRecorder()
	h.IssuesList(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if !strings.Contains(listQuery, "WHERE state = 'in_progress'") {
		t.Errorf("expected the list OQL to filter by state, got %q", listQuery)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Belt slipping") {
		t.Error("expected the filtered issue title to render")
	}
	if !strings.Contains(body, "state=in_progress") {
		t.Error("expected the active filter tab link to render")
	}
}

// TestIssuesList_InvalidStateFilterIgnored confirms a non-whitelisted
// ?state= value is dropped rather than reaching the OQL.
func TestIssuesList_InvalidStateFilterIgnored(t *testing.T) {
	var listQuery string
	server := mockOLU(t, map[string]http.HandlerFunc{
		"POST /api/v1/oql/query": func(w http.ResponseWriter, r *http.Request) {
			templateOQL(w, r, func(q string) []map[string]any {
				if strings.Contains(q, "GROUP BY state") {
					return []map[string]any{}
				}
				// Only the page query is remembered: the count and grouping
				// lookups also read "FROM issues" and would overwrite it.
				if strings.Contains(q, "FETCH NEXT") {
					listQuery = q
				}
				return []map[string]any{}
			})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	req := httptest.NewRequest("GET", "/issues?state=bogus", nil)
	rec := httptest.NewRecorder()
	h.IssuesList(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if strings.Contains(listQuery, "WHERE") {
		t.Errorf("expected no WHERE clause for a non-whitelisted state, got %q", listQuery)
	}
}

// TestIssueReject_RequiresMotivo confirms an empty reason re-renders the
// reject form with an error and never walks the FSM.
func TestIssueReject_RequiresMotivo(t *testing.T) {
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1), "title": "Broken", "state": "reported", "machine_id": float64(1)})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	form := url.Values{"motivo": {""}}
	req := httptest.NewRequest("POST", "/issues/1/reject", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetPathValue("id", "1")
	req = req.WithContext(auth.ContextWithClaims(req.Context(),
		&auth.Claims{UserID: 42, TenantID: 1, Role: "operator"}))
	rec := httptest.NewRecorder()
	h.IssueReject(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("expected 200 (re-render with error), got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "issues.reject.error.motivo_required") {
		t.Error("expected the motivo-required error to be rendered (no walk, no state change)")
	}
}

// TestIssueReject_WithMotivo_WalksWithPayload confirms a non-empty reason
// is carried as the walk payload and denormalized (state + reject_reason).
func TestIssueReject_WithMotivo_WalksWithPayload(t *testing.T) {
	const motivo = "duplicado de #12"
	var walkBody struct {
		Input   string                 `json:"input"`
		Payload map[string]interface{} `json:"payload"`
	}
	var patched map[string]any
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1), "title": "Broken", "state": "reported", "machine_id": float64(1)})
		},
		"POST /api/v2/fsm/machine/1/walk": func(w http.ResponseWriter, r *http.Request) {
			json.NewDecoder(r.Body).Decode(&walkBody)
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"previous": "reported", "current": "rejected", "terminal": true})
		},
		"PATCH /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			json.NewDecoder(r.Body).Decode(&patched)
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1)})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	form := url.Values{"motivo": {motivo}}
	req := httptest.NewRequest("POST", "/issues/1/reject", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetPathValue("id", "1")
	req = req.WithContext(auth.ContextWithClaims(req.Context(),
		&auth.Claims{UserID: 42, TenantID: 1, Role: "operator"}))
	rec := httptest.NewRecorder()
	h.IssueReject(rec, req)

	assertRedirectsTo(t, rec, "/issues/1")
	if walkBody.Input != "reject" {
		t.Errorf("expected walk input 'reject', got %q", walkBody.Input)
	}
	if walkBody.Payload["motivo"] != motivo {
		t.Errorf("expected payload.motivo=%q, got %v", motivo, walkBody.Payload["motivo"])
	}
	if patched["state"] != "rejected" || patched["reject_reason"] != motivo {
		t.Errorf("expected state=rejected and reject_reason set, got %v", patched)
	}
}

// TestIssuesList_RendersAllStateTabsWithCounts confirms the filter bar
// renders one tab per lifecycle state (8) plus the "all" tab, each with
// its own count from the GROUP BY query.
func TestIssuesList_RendersAllStateTabsWithCounts(t *testing.T) {
	server := mockOLU(t, map[string]http.HandlerFunc{
		"POST /api/v1/oql/query": func(w http.ResponseWriter, r *http.Request) {
			templateOQL(w, r, func(q string) []map[string]any {
				if strings.Contains(q, "GROUP BY state") {
					return []map[string]any{
						{"state": "reported", "c": float64(1)},
						{"state": "in_progress", "c": float64(2)},
					}
				}
				return []map[string]any{}
			})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	req := httptest.NewRequest("GET", "/issues", nil)
	rec := httptest.NewRecorder()
	h.IssuesList(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	body := rec.Body.String()
	for _, st := range []string{"reported", "triaged", "in_progress", "on_hold", "resolved", "closed", "rejected", "duplicate"} {
		if !strings.Contains(body, "issues.state."+st) {
			t.Errorf("expected a tab for state %q", st)
		}
	}
	if !strings.Contains(body, "issues.state.in_progress (2)") {
		t.Error("expected the in_progress tab to show its count (2)")
	}
	if !strings.Contains(body, "issues.all (3)") {
		t.Error("expected the all tab to show the summed count (3)")
	}
}

// TestIssuesList_NoFilters_NoWhereClause confirms a bare /issues request
// filters nothing server-side, while the toolbar, state tabs and filter panel
// are rendered.
func TestIssuesList_NoFilters_NoWhereClause(t *testing.T) {
	var listQuery string
	server := mockOLU(t, map[string]http.HandlerFunc{
		"POST /api/v1/oql/query": func(w http.ResponseWriter, r *http.Request) {
			templateOQL(w, r, func(q string) []map[string]any {
				if strings.Contains(q, "GROUP BY state") {
					return []map[string]any{}
				}
				// Only the page query is remembered: the count and grouping
				// lookups also read "FROM issues" and would overwrite it.
				if strings.Contains(q, "FETCH NEXT") {
					listQuery = q
				}
				return []map[string]any{}
			})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	req := httptest.NewRequest("GET", "/issues", nil)
	rec := httptest.NewRecorder()
	h.IssuesList(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if strings.Contains(listQuery, "WHERE") || strings.Contains(listQuery, "LIKE") {
		t.Errorf("expected no filters in the query, got %q", listQuery)
	}
	body := rec.Body.String()
	for _, want := range []string{`name="q"`, "issues.search_placeholder", "issues.filter.button", "issues.filter.assignee", "issues.filter.group.classification", `id="issue-filters"`, "md:grid-cols-3"} {
		if !strings.Contains(body, want) {
			t.Errorf("expected %q in the rendered list page", want)
		}
	}
}

// TestIssuesList_SearchFiltersQuery confirms ?q= is applied server-side: the
// page query carries a title LIKE and the box keeps the submitted value.
func TestIssuesList_SearchFiltersQuery(t *testing.T) {
	var listQuery string
	server := mockOLU(t, map[string]http.HandlerFunc{
		"POST /api/v1/oql/query": func(w http.ResponseWriter, r *http.Request) {
			templateOQL(w, r, func(q string) []map[string]any {
				if strings.Contains(q, "GROUP BY state") || strings.Contains(q, "FROM assets") {
					return []map[string]any{}
				}
				if strings.Contains(q, "FETCH NEXT") {
					listQuery = q
				}
				return []map[string]any{
					{"id": float64(7), "title": "Belt slipping", "state": "reported"},
				}
			})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	req := httptest.NewRequest("GET", "/issues?q=belt", nil)
	rec := httptest.NewRecorder()
	h.IssuesList(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if !strings.Contains(listQuery, "title LIKE '%belt%'") {
		t.Errorf("expected the search in the page query, got %q", listQuery)
	}
	if !strings.Contains(rec.Body.String(), `value="belt"`) {
		t.Error("expected the search input to keep the submitted value")
	}
}

// TestIssuesList_SearchResolvesAssetName confirms the search still matches
// the linked asset's name: the fragment is resolved to asset ids and the page
// query widens the title pattern to that set.
func TestIssuesList_SearchResolvesAssetName(t *testing.T) {
	var listQuery string
	server := mockOLU(t, map[string]http.HandlerFunc{
		"POST /api/v1/oql/query": func(w http.ResponseWriter, r *http.Request) {
			templateOQL(w, r, func(q string) []map[string]any {
				if strings.Contains(q, "GROUP BY state") {
					return []map[string]any{}
				}
				if strings.Contains(q, "FROM assets") {
					return []map[string]any{{"id": float64(9)}}
				}
				if strings.Contains(q, "FETCH NEXT") {
					listQuery = q
				}
				return []map[string]any{
					{"id": float64(1), "title": "Motor overheat", "state": "reported", "asset_id": float64(9)},
				}
			})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	req := httptest.NewRequest("GET", "/issues?q=vh01", nil)
	rec := httptest.NewRecorder()
	h.IssuesList(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if !strings.Contains(listQuery, "title LIKE '%vh01%'") {
		t.Errorf("expected the title pattern, got %q", listQuery)
	}
	if !strings.Contains(listQuery, "asset_id IN (9)") {
		t.Errorf("expected the resolved asset id in the query, got %q", listQuery)
	}
}

// TestIssuesList_SearchCombinesWithState confirms the state filter and the
// search apply together, and every state tab link carries the term.
func TestIssuesList_SearchCombinesWithState(t *testing.T) {
	var listQuery string
	server := mockOLU(t, map[string]http.HandlerFunc{
		"POST /api/v1/oql/query": func(w http.ResponseWriter, r *http.Request) {
			templateOQL(w, r, func(q string) []map[string]any {
				if strings.Contains(q, "GROUP BY state") || strings.Contains(q, "FROM assets") {
					return []map[string]any{}
				}
				if strings.Contains(q, "FETCH NEXT") {
					listQuery = q
				}
				return []map[string]any{
					{"id": float64(3), "title": "Motor hot", "state": "in_progress"},
				}
			})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	req := httptest.NewRequest("GET", "/issues?state=in_progress&q=motor", nil)
	rec := httptest.NewRecorder()
	h.IssuesList(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if !strings.Contains(listQuery, "state = 'in_progress'") {
		t.Errorf("expected the state filter in the query, got %q", listQuery)
	}
	if !strings.Contains(listQuery, "title LIKE '%motor%'") {
		t.Errorf("expected the text filter in the query, got %q", listQuery)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "q=motor") {
		t.Error("expected the state tabs to keep the active search")
	}
	if !strings.Contains(body, `value="motor"`) {
		t.Error("expected the search input to be prefilled")
	}
}

// TestIssuesList_FilterFormKeepsStateTab confirms the filter form carries the
// active state as a hidden field, so applying the filters doesn't silently
// drop the state tab.
func TestIssuesList_FilterFormKeepsStateTab(t *testing.T) {
	server := mockOLU(t, map[string]http.HandlerFunc{})
	defer server.Close()
	h := newHandler(t, server)

	req := httptest.NewRequest("GET", "/issues?state=triaged", nil)
	rec := httptest.NewRecorder()
	h.IssuesList(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `name="state"`) || !strings.Contains(body, `value="triaged"`) {
		t.Error("expected the state to ride along as a hidden form field")
	}
}

// TestIssuesList_EmptyFiltersMessage confirms an empty result with filters
// active explains that nothing matched, instead of "No issues yet".
func TestIssuesList_EmptyFiltersMessage(t *testing.T) {
	server := mockOLU(t, map[string]http.HandlerFunc{})
	defer server.Close()
	h := newHandler(t, server)

	req := httptest.NewRequest("GET", "/issues?q=zzz", nil)
	rec := httptest.NewRecorder()
	h.IssuesList(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "issues.filter.empty") {
		t.Error("expected the filtered-empty message to come from t()")
	}
	if strings.Contains(body, ">issues.empty<") {
		t.Error("expected the plain empty message not to render when filtering")
	}
}

// issueListQueries captures the three OQL statements the list runs.
type issueListQueries struct {
	counts string
	total  string
	page   string
}

// captureIssueList runs IssuesList against a mock xolu and returns the OQL it
// issued, so filter tests assert on the query instead of the rendered markup.
func captureIssueList(t *testing.T, target string, claims *auth.Claims) issueListQueries {
	t.Helper()
	var got issueListQueries
	server := mockOLU(t, map[string]http.HandlerFunc{
		"POST /api/v1/oql/query": func(w http.ResponseWriter, r *http.Request) {
			templateOQL(w, r, func(q string) []map[string]any {
				switch {
				case strings.Contains(q, "GROUP BY state"):
					got.counts = q
				case strings.HasPrefix(q, "SELECT COUNT(*)"):
					got.total = q
					return []map[string]any{{"c": float64(0)}}
				case strings.Contains(q, "FETCH NEXT"):
					got.page = q
				}
				return []map[string]any{}
			})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	req := httptest.NewRequest("GET", target, nil)
	if claims != nil {
		req = req.WithContext(auth.ContextWithClaims(req.Context(), claims))
	}
	rec := httptest.NewRecorder()
	h.IssuesList(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	return got
}

// TestIssueSLAStatus covers the row badge classification, including the
// states where the resolution clock has already stopped.
func TestIssueSLAStatus(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) string { return now.Add(d).Format(time.RFC3339) }

	cases := []struct {
		name     string
		deadline string
		state    string
		want     string
	}{
		{"no deadline", "", "reported", ""},
		{"bad format", "not-a-date", "reported", ""},
		{"overdue", at(-time.Hour), "in_progress", issueSLAOverdue},
		{"due soon", at(time.Hour), "in_progress", issueSLADueSoon},
		{"due soon at the window edge", at(issueSLADueSoonWindow), "reported", issueSLADueSoon},
		{"on time", at(48 * time.Hour), "reported", issueSLAOnTime},
		{"closed hides the badge", at(-time.Hour), "closed", ""},
		{"resolved hides the badge", at(time.Hour), "resolved", ""},
		{"rejected hides the badge", at(-time.Hour), "rejected", ""},
	}
	for _, tc := range cases {
		if got := issueSLAStatus(tc.deadline, tc.state, now); got != tc.want {
			t.Errorf("%s: expected %q, got %q", tc.name, tc.want, got)
		}
	}
}

// TestIssuesList_AssigneeUnassignedFilter confirms ?assignee=none matches
// both a missing assignee field and a zero id.
func TestIssuesList_AssigneeUnassignedFilter(t *testing.T) {
	got := captureIssueList(t, "/issues?assignee=none", nil)
	if !strings.Contains(got.page, "(assignee IS NULL OR assignee = 0)") {
		t.Errorf("expected the unassigned predicate, got %q", got.page)
	}
}

// TestIssuesList_AssigneeMeFilter confirms ?assignee=me resolves to the
// session user's id.
func TestIssuesList_AssigneeMeFilter(t *testing.T) {
	got := captureIssueList(t, "/issues?assignee=me", &auth.Claims{UserID: 42, TenantID: 1, Role: "operator"})
	if !strings.Contains(got.page, "assignee = 42") {
		t.Errorf("expected the session user id, got %q", got.page)
	}
}

// TestIssuesList_AssigneeMeWithoutSession confirms "me" without a session
// matches nothing instead of silently listing the unassigned issues.
func TestIssuesList_AssigneeMeWithoutSession(t *testing.T) {
	got := captureIssueList(t, "/issues?assignee=me", nil)
	if !strings.Contains(got.page, "assignee = -1") {
		t.Errorf("expected a match-nothing predicate, got %q", got.page)
	}
}

// TestIssuesList_SLAOverdueFilter confirms ?sla=overdue only considers open
// issues whose active SLA deadline has passed.
func TestIssuesList_SLAOverdueFilter(t *testing.T) {
	got := captureIssueList(t, "/issues?sla=overdue", nil)
	for _, want := range []string{
		"first_response_at IS NULL OR first_response_at = ''",
		"sla_first_response_deadline IS NOT NULL",
		"sla_resolution_deadline IS NOT NULL",
		"state NOT IN ('resolved', 'closed', 'rejected', 'duplicate')",
	} {
		if !strings.Contains(got.page, want) {
			t.Errorf("expected %q in the overdue predicate, got %q", want, got.page)
		}
	}
}

// TestIssuesList_SLANoneFilter confirms ?sla=none matches issues without an
// active SLA deadline.
func TestIssuesList_SLANoneFilter(t *testing.T) {
	got := captureIssueList(t, "/issues?sla=none", nil)
	for _, want := range []string{
		"WHEN NOT (state NOT IN ('resolved', 'closed', 'rejected', 'duplicate')) THEN ''",
		"sla_first_response_deadline IS NULL OR sla_first_response_deadline = ''",
		"sla_resolution_deadline IS NULL OR sla_resolution_deadline = ''",
	} {
		if !strings.Contains(got.page, want) {
			t.Errorf("expected %q in the no-SLA predicate, got %q", want, got.page)
		}
	}
}

// TestIssuesList_DateRangeFilter confirms the creation-date bounds become
// inclusive RFC3339 comparisons.
func TestIssuesList_DateRangeFilter(t *testing.T) {
	got := captureIssueList(t, "/issues?from=2026-01-01&to=2026-01-31", nil)
	if !strings.Contains(got.page, "created_at >= '2026-01-01T00:00:00Z'") {
		t.Errorf("expected the lower date bound, got %q", got.page)
	}
	if !strings.Contains(got.page, "created_at <= '2026-01-31T23:59:59Z'") {
		t.Errorf("expected the upper date bound, got %q", got.page)
	}
}

// TestIssuesList_EnumFilters confirms priority, severity and asset category
// become quoted equality predicates, and that the app channel also matches
// rows created before the field existed.
func TestIssuesList_EnumFilters(t *testing.T) {
	got := captureIssueList(t, "/issues?priority=high&severity=major&category=critico&channel=app", nil)
	for _, want := range []string{
		"priority = 'high'",
		"severity = 'major'",
		"asset_category = 'critico'",
		"(channel = 'app' OR channel IS NULL OR channel = '')",
	} {
		if !strings.Contains(got.page, want) {
			t.Errorf("expected %q in the query, got %q", want, got.page)
		}
	}
}

// TestIssuesList_UnknownFilterValuesDropped confirms hand-edited values that
// are not in a whitelist never reach the OQL.
func TestIssuesList_UnknownFilterValuesDropped(t *testing.T) {
	got := captureIssueList(t, "/issues?priority=DROP&severity=x&category=y&channel=z&sla=bogus&from=notadate&assignee=abc&reporter=def", nil)
	if strings.Contains(got.page, "WHERE") {
		t.Errorf("expected every invalid filter to be dropped, got %q", got.page)
	}
	if strings.Contains(got.total, "WHERE") {
		t.Errorf("expected the count query to be unfiltered too, got %q", got.total)
	}
}

// TestIssuesList_PaginationOutOfRangeClamps confirms ?page= beyond the last
// page lands on the last one instead of an empty page.
func TestIssuesList_PaginationOutOfRangeClamps(t *testing.T) {
	var pageQuery string
	server := mockOLU(t, map[string]http.HandlerFunc{
		"POST /api/v1/oql/query": func(w http.ResponseWriter, r *http.Request) {
			templateOQL(w, r, func(q string) []map[string]any {
				switch {
				case strings.Contains(q, "GROUP BY state"):
					return []map[string]any{}
				case strings.HasPrefix(q, "SELECT COUNT(*)"):
					return []map[string]any{{"c": float64(60)}}
				case strings.Contains(q, "FETCH NEXT"):
					pageQuery = q
				}
				return []map[string]any{}
			})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	// 60 rows at 25 per page is three pages, so ?page=9 must clamp to 3.
	req := httptest.NewRequest("GET", "/issues?page=9", nil)
	rec := httptest.NewRecorder()
	h.IssuesList(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if !strings.Contains(pageQuery, "OFFSET 50 ROWS FETCH NEXT 25 ROWS ONLY") {
		t.Errorf("expected the last page offset, got %q", pageQuery)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "page=2") {
		t.Error("expected the pagination links in the page")
	}
	if !strings.Contains(body, "60") {
		t.Error("expected the total in the showing line")
	}
}

// TestIssuesList_AssetNameFilterResolvesIds confirms a name fragment in
// ?asset= is resolved to asset ids before building the query.
func TestIssuesList_AssetNameFilterResolvesIds(t *testing.T) {
	var pageQuery string
	server := mockOLU(t, map[string]http.HandlerFunc{
		"POST /api/v1/oql/query": func(w http.ResponseWriter, r *http.Request) {
			templateOQL(w, r, func(q string) []map[string]any {
				switch {
				case strings.Contains(q, "GROUP BY state"):
					return []map[string]any{}
				case strings.Contains(q, "FROM assets"):
					return []map[string]any{{"id": float64(4)}, {"id": float64(5)}}
				case strings.Contains(q, "FETCH NEXT"):
					pageQuery = q
				}
				return []map[string]any{}
			})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	req := httptest.NewRequest("GET", "/issues?asset=pump", nil)
	rec := httptest.NewRecorder()
	h.IssuesList(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if !strings.Contains(pageQuery, "asset_id IN (4, 5)") {
		t.Errorf("expected the resolved asset ids, got %q", pageQuery)
	}
}

// TestIssuesList_RowBadgesAndChannel confirms each row shows its priority,
// SLA state and channel, not just the lifecycle state.
func TestIssuesList_RowBadgesAndChannel(t *testing.T) {
	past := time.Now().UTC().Add(-48 * time.Hour).Format(time.RFC3339)
	server := mockOLU(t, map[string]http.HandlerFunc{
		"POST /api/v1/oql/query": func(w http.ResponseWriter, r *http.Request) {
			templateOQL(w, r, func(q string) []map[string]any {
				if strings.Contains(q, "GROUP BY state") || strings.HasPrefix(q, "SELECT COUNT(*)") {
					return []map[string]any{}
				}
				if strings.Contains(q, "FROM issues") && strings.Contains(q, "FETCH NEXT") {
					return []map[string]any{{
						"id":                      float64(1),
						"title":                   "Leaking valve",
						"state":                   "in_progress",
						"priority":                "high",
						"sla_resolution_deadline": past,
						"channel":                 "qr",
					}}
				}
				return []map[string]any{}
			})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	req := httptest.NewRequest("GET", "/issues", nil)
	rec := httptest.NewRecorder()
	h.IssuesList(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"issues.priority.high", "issues.sla.overdue_by", "issues.channel.qr"} {
		if !strings.Contains(body, want) {
			t.Errorf("expected %q on the row", want)
		}
	}
}

func renderIssueH(t *testing.T, h mi.H) string {
	t.Helper()
	var buf bytes.Buffer
	if err := h(&mi.Builder{}).Render(&buf); err != nil {
		t.Fatalf("render failed: %v", err)
	}
	return buf.String()
}

func TestIssueSLAIndicator(t *testing.T) {
	now := time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)
	identity := func(key string, args ...any) string { return key }

	if got := issueSLAIndicatorFromDeadline("", "reported", now, identity); got == nil {
		t.Fatal("expected an indicator for an open issue without a deadline")
	} else if body := renderIssueH(t, got); !strings.Contains(body, "issues.sla.none") {
		t.Errorf("open issue without deadline should say no SLA, got %q", body)
	}
	if got := issueSLAIndicatorFromDeadline(now.Add(-2*time.Hour).Format(time.RFC3339), "reported", now, identity); got == nil {
		t.Fatal("expected an indicator for an overdue open issue")
	} else if body := renderIssueH(t, got); !strings.Contains(body, "issues.sla.overdue_by") || !strings.Contains(body, "schedule") {
		t.Errorf("overdue indicator missing label or icon: %q", body)
	}
	if got := issueSLAIndicatorFromDeadline(now.Add(2*time.Hour).Format(time.RFC3339), "in_progress", now, identity); got == nil {
		t.Fatal("expected an indicator for a due-soon open issue")
	} else if body := renderIssueH(t, got); !strings.Contains(body, "issues.sla.remaining") {
		t.Errorf("due-soon indicator missing remaining label: %q", body)
	}
	if got := issueSLAIndicatorFromDeadline(now.Add(2*time.Hour).Format(time.RFC3339), "resolved", now, identity); got != nil {
		t.Error("closed issue should not show an SLA indicator")
	}

	// Before first response, the active SLA is first response.
	frOnly := issueSLAIndicator("", now.Add(-time.Hour).Format(time.RFC3339), now.Add(48*time.Hour).Format(time.RFC3339), "reported", now, identity)
	if frOnly == nil || !strings.Contains(renderIssueH(t, frOnly), "issues.sla.overdue_by") {
		t.Error("expected first-response SLA to be active before first response")
	}

	// After first response, the active SLA is resolution.
	resOnly := issueSLAIndicator(now.Add(-30*time.Minute).Format(time.RFC3339), now.Add(-time.Hour).Format(time.RFC3339), now.Add(48*time.Hour).Format(time.RFC3339), "in_progress", now, identity)
	if resOnly == nil || strings.Contains(renderIssueH(t, resOnly), "issues.sla.overdue_by") {
		t.Error("expected resolution SLA to be active after first response")
	}
}

func TestParseIssueListFiltersSort(t *testing.T) {
	for input, want := range map[string]string{
		"":         "",
		"newest":   "",
		"oldest":   issueSortOldest,
		"priority": issueSortPriority,
		"sla":      issueSortSLA,
		"bogus":    "",
	} {
		got := parseIssueListFilters(url.Values{"sort": {input}}).Sort
		if got != want {
			t.Errorf("sort %q = %q, want %q", input, got, want)
		}
	}
}

func TestIssueListPageQuerySort(t *testing.T) {
	newest := issueListPageQuery(nil, issueSortNewest, 1, 25)
	if !strings.Contains(newest, "ORDER BY id DESC") {
		t.Errorf("newest query = %q", newest)
	}
	oldest := issueListPageQuery(nil, issueSortOldest, 2, 25)
	if !strings.Contains(oldest, "ORDER BY id ASC") || !strings.Contains(oldest, "OFFSET 25 ROWS") {
		t.Errorf("oldest query = %q", oldest)
	}
}

func TestIssueListFilterBarNoAutoSubmit(t *testing.T) {
	identity := func(key string, args ...any) string { return key }
	body := renderIssueH(t, issueListFilterBar(IssueListFilters{Search: "pump", Sort: issueSortPriority}, map[string]int{}, identity))
	if strings.Contains(body, "onchange") {
		t.Error("filter bar must not auto-submit when a filter changes")
	}
	if got := strings.Count(body, "issues.filter.apply"); got != 1 {
		t.Errorf("filter bar has %d apply buttons, want exactly 1", got)
	}
	for _, want := range []string{`method="get"`, `action="/issues"`, "issues.filter.apply", "issues.filter.active", "sort=priority"} {
		if !strings.Contains(body, want) {
			t.Errorf("expected %q in the filter bar", want)
		}
	}
}

func TestIssueListFiltersFilterCount(t *testing.T) {
	f := IssueListFilters{Search: "pump", State: "reported", Sort: issueSortPriority}
	if got := f.FilterCount(); got != 0 {
		t.Errorf("search, state and sort should not count, got %d", got)
	}
	f.Priority = "high"
	f.SLA = issueSLAOverdue
	f.Assignee = "me"
	if got := f.FilterCount(); got != 3 {
		t.Errorf("FilterCount() = %d, want 3", got)
	}
}

func TestIssueListFilterBarRendersFilterPanel(t *testing.T) {
	identity := func(key string, args ...any) string { return key }
	body := renderIssueH(t, issueListFilterBar(IssueListFilters{Priority: "high"}, map[string]int{}, identity))
	for _, want := range []string{`id="issue-filters"`, `id="issue-filters-toggle"`, `aria-controls="issue-filters"`, `aria-expanded="true"`, `type="button"`, "<details", "<summary", "issues.filter.button", "(1)", "issues.filter.group.classification", "issues.filter.advanced", "issues.filter.any"} {
		if !strings.Contains(body, want) {
			t.Errorf("expected %q in the filter workspace", want)
		}
	}
	if strings.Contains(body, `hidden="hidden"`) {
		t.Error("filter panel should be visible when a filter is active")
	}
	if strings.Contains(body, "<aside") {
		t.Error("filters should render as a panel above the list, not in a sidebar")
	}
	for _, gone := range []string{"[details[open]~", "peer-checked:block", "group-open/filters"} {
		if strings.Contains(body, gone) {
			t.Errorf("filter visibility must not depend on generated CSS %q", gone)
		}
	}
	advanced := strings.Index(body, `class="mt-3 grid grid-cols-1 gap-4 md:grid-cols-2"`)
	if advanced < 0 {
		t.Fatal("advanced filter grid not found")
	}
	if got := strings.Count(body[advanced:], `class="space-y-4"`); got < 2 {
		t.Errorf("advanced filters should use two vertical columns, found %d column wrappers", got)
	}
	for _, gone := range []string{
		"issues.filter.shortcuts", "issues.view.mine", "issues.filter.group.asset",
		"issues.filter.priority_all", "issues.filter.channel_all", "issues.filter.assignee_all",
		"issues.filter.reporter_all", "issues.filter.severity_all", "issues.filter.category_all",
		"issues.filter.sla_all",
	} {
		if strings.Contains(body, gone) {
			t.Errorf("unexpected %q in the filter workspace", gone)
		}
	}
}

func TestIssueListFilterBarToggleDefaultsClosed(t *testing.T) {
	identity := func(key string, args ...any) string { return key }
	empty := renderIssueH(t, issueListFilterBar(IssueListFilters{}, map[string]int{}, identity))
	if !strings.Contains(empty, `aria-expanded="false"`) {
		t.Error("filter toggle should report collapsed when no filter is active")
	}
	if !strings.Contains(empty, `hidden="hidden"`) {
		t.Error("filter panel should be hidden when no filter is active")
	}
	active := renderIssueH(t, issueListFilterBar(IssueListFilters{Priority: "high"}, map[string]int{}, identity))
	if !strings.Contains(active, `aria-expanded="true"`) {
		t.Error("filter toggle should report expanded when a filter is active")
	}
	if strings.Contains(active, `hidden="hidden"`) {
		t.Error("filter panel should be visible when a filter is active")
	}
}

func TestIssueListFilterBarAdvancedDetailsOpenWhenActive(t *testing.T) {
	identity := func(key string, args ...any) string { return key }
	collapsed := renderIssueH(t, issueListFilterBar(IssueListFilters{}, map[string]int{}, identity))
	if strings.Contains(collapsed, `open="open"`) {
		t.Error("advanced filters should be collapsed when no advanced filter is active")
	}
	expanded := renderIssueH(t, issueListFilterBar(IssueListFilters{Severity: "major"}, map[string]int{}, identity))
	if !strings.Contains(expanded, `open="open"`) {
		t.Error("advanced filters should be open when an advanced filter is active")
	}
}

func TestIssueListWorkspaceWrapsListInFilterForm(t *testing.T) {
	identity := func(key string, args ...any) string { return key }
	content := mi.H(func(b *mi.Builder) mi.Node {
		return b.Div(mi.ID("issue-content-marker"), "content")
	})
	body := renderIssueH(t, issueListWorkspace(IssueListFilters{}, map[string]int{}, content, nil, identity))
	form := strings.Index(body, "<form")
	toggle := strings.Index(body, `id="issue-filters-toggle"`)
	filters := strings.Index(body, `id="issue-filters"`)
	marker := strings.Index(body, "issue-content-marker")
	if form < 0 || toggle < form || filters < toggle || marker < filters {
		t.Errorf("expected form < filter toggle < filter panel < list content, got form=%d toggle=%d filters=%d content=%d", form, toggle, filters, marker)
	}
	if strings.Contains(body, "<aside") {
		t.Error("filters should not render in a sidebar")
	}
}

func TestIssueListFilterBarShowsActiveFiltersAndClear(t *testing.T) {
	identity := func(key string, args ...any) string { return key }
	empty := renderIssueH(t, issueListFilterBar(IssueListFilters{}, map[string]int{}, identity))
	if strings.Contains(empty, "issues.filter.clear") {
		t.Error("clear link should not render without active filters")
	}
	active := renderIssueH(t, issueListFilterBar(IssueListFilters{Priority: "high"}, map[string]int{}, identity))
	for _, want := range []string{"issues.filter.active", "issues.filter.clear", "issues.priority.high"} {
		if !strings.Contains(active, want) {
			t.Errorf("expected %q in the active filter bar", want)
		}
	}
}

func TestIssueListBuckets(t *testing.T) {
	priority := issueListBuckets(issueSortPriority)
	if len(priority) != 5 || !strings.Contains(priority[0].Where, "critical") {
		t.Errorf("unexpected priority buckets: %#v", priority)
	}
	// SLA sort is handled in memory so it can use the active SLA deadline.
	if got := issueListBuckets(issueSortSLA); got != nil {
		t.Errorf("sla should not use SQL buckets: %#v", got)
	}
	if got := issueListBuckets(issueSortNewest); got != nil {
		t.Errorf("newest should not use buckets: %#v", got)
	}
}

func TestAssetCategoryFromCriticality(t *testing.T) {
	cases := []struct {
		criticality string
		want        string
	}{
		{"High", "critico"},
		{"Medium", "normal"},
		{"Low", "normal"},
		{"", "normal"},
		{"Extrema", "normal"}, // unrecognised -> default
	}
	for _, c := range cases {
		if got := assetCategoryFromCriticality(c.criticality); got != c.want {
			t.Errorf("assetCategoryFromCriticality(%q) = %q, want %q", c.criticality, got, c.want)
		}
	}
}

func TestCalculateSLADeadline(t *testing.T) {
	base := time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)
	if got := calculateSLADeadline("critical", "critico", base); got != "2026-10-28T16:00:00Z" {
		t.Errorf("critico/critical = %q", got)
	}
	if got := calculateSLADeadline("high", "critico", base); got != "2026-10-29T12:00:00Z" {
		t.Errorf("critico/high = %q", got)
	}
	if got := calculateSLADeadline("medium", "critico", base); got != "2026-10-29T12:00:00Z" {
		t.Errorf("critico/medium = %q", got)
	}
	if got := calculateSLADeadline("low", "critico", base); got != "2026-10-30T12:00:00Z" {
		t.Errorf("critico/low = %q", got)
	}
	if got := calculateSLADeadline("critical", "normal", base); got != "2026-10-29T12:00:00Z" {
		t.Errorf("normal/critical = %q", got)
	}
	if got := calculateSLADeadline("high", "normal", base); got != "2026-10-30T12:00:00Z" {
		t.Errorf("normal/high = %q", got)
	}
	if got := calculateSLADeadline("medium", "normal", base); got != "2026-10-31T12:00:00Z" {
		t.Errorf("normal/medium = %q", got)
	}
	if got := calculateSLADeadline("low", "normal", base); got != "2026-11-04T12:00:00Z" {
		t.Errorf("normal/low = %q", got)
	}
	if got := calculateSLADeadline("unknown", "unknown", base); got != "2026-10-30T12:00:00Z" {
		t.Errorf("default = %q", got)
	}
}

func TestIssueCreate_WithAsset_SetsAssetCategoryCritical(t *testing.T) {
	var created map[string]any
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v1/assets/7": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(7), "name": "Pump 1", "type_id": float64(3), "criticality": "Alta"})
		},
		"POST /api/v1/oql/query": func(w http.ResponseWriter, r *http.Request) {
			templateOQL(w, r, func(q string) []map[string]any { return nil })
		},
		"GET /api/v2/fsm/def": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"definitions": []map[string]any{{"id": float64(1), "name": "seam_issue_lifecycle"}}})
		},
		"POST /api/v2/fsm/machine": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1), "state": "reported"})
		},
		"POST /api/v1/issues": func(w http.ResponseWriter, r *http.Request) {
			json.NewDecoder(r.Body).Decode(&created)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1)})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	rec := postForm(t, h.IssueCreate, "/issues", url.Values{
		"title":    {"Pump making noise"},
		"asset_id": {"7"},
		"priority": {"critical"},
	})
	assertRedirectsTo(t, rec, "/issues/1")
	if created == nil {
		t.Fatal("xolu.Create for issues was never called")
	}
	if created["asset_category"] != "critico" {
		t.Errorf("expected asset_category=critico for a critical asset, got %v", created["asset_category"])
	}
	if _, ok := created["sla_first_response_deadline"]; !ok {
		t.Error("expected sla_first_response_deadline to be set on issue creation")
	}
	if _, ok := created["sla_resolution_deadline"]; !ok {
		t.Error("expected sla_resolution_deadline to be set on issue creation")
	}
}

func TestIssueCreate_WithoutAsset_DefaultsCategoryNormal(t *testing.T) {
	var created map[string]any
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v2/fsm/def": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"definitions": []map[string]any{{"id": float64(1), "name": "seam_issue_lifecycle"}}})
		},
		"POST /api/v2/fsm/machine": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1), "state": "reported"})
		},
		"POST /api/v1/issues": func(w http.ResponseWriter, r *http.Request) {
			json.NewDecoder(r.Body).Decode(&created)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1)})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	rec := postForm(t, h.IssueCreate, "/issues", url.Values{
		"title":    {"No asset here"},
		"priority": {"high"},
	})
	if rec.Code != http.StatusOK {
		t.Errorf("expected 200 (re-render with error), got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "issues.error.asset_required") {
		t.Error("expected the asset-required error key when no asset is linked")
	}
	if created != nil {
		t.Error("expected no issue to be created when asset_id is missing")
	}
}

func TestIssueDetail_ShowsLinkedAssetInfo(t *testing.T) {
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1), "title": "Test Issue", "asset_id": float64(9)})
		},
		"GET /api/v1/assets/9": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{
				"id": float64(9), "name": "Excavadora CAT 320",
				"type_id": float64(3), "location_id": float64(5), "criticality": "Alta",
			})
		},
		"GET /api/v1/asset_types/3": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(3), "name": "Maquinaria"})
		},
		"GET /api/v1/locations/5": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(5), "short_name": "Planta Norte"})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	req := httptest.NewRequest("GET", "/issues/1", nil)
	req.SetPathValue("id", "1")
	rec := httptest.NewRecorder()
	h.IssueDetail(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"Excavadora CAT 320", "Maquinaria", "Planta Norte", "issues.asset.category.critico"} {
		if !strings.Contains(body, want) {
			t.Errorf("expected %q in the detail page", want)
		}
	}
}

func TestIssueDetail_NoAsset_OmitsAssetInfo(t *testing.T) {
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1), "title": "No asset"})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	req := httptest.NewRequest("GET", "/issues/1", nil)
	req.SetPathValue("id", "1")
	rec := httptest.NewRecorder()
	h.IssueDetail(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "issues.asset.category") {
		t.Error("expected no asset info section when the issue has no linked asset")
	}
}

func TestIssueDetail_MissingAsset_ShowsUnavailableNote(t *testing.T) {
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1), "title": "Dangling asset", "asset_id": float64(999)})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	req := httptest.NewRequest("GET", "/issues/1", nil)
	req.SetPathValue("id", "1")
	rec := httptest.NewRecorder()
	h.IssueDetail(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 (page must not break), got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "issues.asset.unavailable") {
		t.Error("expected the asset-unavailable note when the linked asset cannot be read")
	}
}

// TestIssueDetail_ShowsHistory confirms the detail page renders the machine
// history chronologically with action, resolved author, timestamp and the
// rejection reason.
func TestIssueDetail_ShowsHistory(t *testing.T) {
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{
				"id": float64(1), "title": "Pump leaking", "state": "rejected",
				"machine_id": float64(7), "reported_by": float64(42),
				"created_at": "2026-10-20T10:00:00Z",
			})
		},
		"GET /api/v1/users/42": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(42), "name": "Horacio Lopez"})
		},
		"GET /api/v1/users/9": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(9), "name": "Ana Diaz"})
		},
		"GET /api/v2/fsm/machine/7/history": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{
				"machine": float64(7),
				"entries": []map[string]any{
					{"id": float64(1), "to": "reported", "note": "machine created", "at": "2026-10-20T10:00:00Z"},
					{"id": float64(2), "from": "reported", "to": "in_progress", "input": "start",
						"payload": map[string]any{"actor": float64(9)}, "at": "2026-10-20T11:00:00Z"},
					{"id": float64(3), "from": "in_progress", "to": "rejected", "input": "reject",
						"payload": map[string]any{"actor": float64(9), "motivo": "duplicado de #12"}, "at": "2026-10-20T12:00:00Z"},
				},
			})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	req := httptest.NewRequest("GET", "/issues/1", nil)
	req.SetPathValue("id", "1")
	rec := httptest.NewRecorder()
	h.IssueDetail(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"issues.history.title",
		"issues.history.created",
		"issues.history.action.start",
		"issues.history.action.reject",
		"Horacio Lopez",
		"Ana Diaz",
		"2026-10-20T12:00:00Z",
		"duplicado de #12",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("expected detail body to contain %q", want)
		}
	}
}

// TestIssueStart_WalkCarriesActor confirms the walk payload records the
// session user as the action's author.
func TestIssueStart_WalkCarriesActor(t *testing.T) {
	var walkBody struct {
		Input   string                 `json:"input"`
		Payload map[string]interface{} `json:"payload"`
	}
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1), "state": "reported", "machine_id": float64(1)})
		},
		"POST /api/v2/fsm/machine/1/walk": func(w http.ResponseWriter, r *http.Request) {
			json.NewDecoder(r.Body).Decode(&walkBody)
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"previous": "reported", "current": "in_progress", "terminal": false})
		},
		"PATCH /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1)})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	req := httptest.NewRequest("POST", "/issues/1/start", nil)
	req.SetPathValue("id", "1")
	req = req.WithContext(auth.ContextWithClaims(req.Context(),
		&auth.Claims{UserID: 42, TenantID: 1, Role: "manager"}))
	rec := httptest.NewRecorder()
	h.IssueStart(rec, req)

	assertRedirectsTo(t, rec, "/issues/1")
	if walkBody.Input != "start" {
		t.Errorf("expected walk input 'start', got %q", walkBody.Input)
	}
	if walkBody.Payload["actor"] != float64(42) {
		t.Errorf("expected payload.actor=42, got %v", walkBody.Payload["actor"])
	}
}

// --- Assign responsible (card 4) ---

// postIssueForm posts a form to an issue action, setting the {id} path
// value the handler reads (the router does that in production). The role
// is injected as the session's claims: the assign action is administrative,
// so its tests need to say who is posting.
func postIssueForm(t *testing.T, h http.HandlerFunc, id, target string, fields url.Values, role string) *httptest.ResponseRecorder {
	t.Helper()
	return postIssueFormAs(t, h, id, target, fields, role, 42)
}

// postIssueFormAs posts a form as a user with the given role and id, so
// the tests can act as the issue's responsible (or as somebody else).
func postIssueFormAs(t *testing.T, h http.HandlerFunc, id, target string, fields url.Values, role string, userID int64) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("POST", target, strings.NewReader(fields.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetPathValue("id", id)
	req = req.WithContext(auth.ContextWithClaims(req.Context(),
		&auth.Claims{UserID: userID, TenantID: 1, Role: role}))
	rec := httptest.NewRecorder()
	h(rec, req)
	return rec
}

// getIssueDetail fetches the detail page of an issue as a user with the
// given role, so the tests can tell an admin's view from another's.
func getIssueDetail(t *testing.T, h http.HandlerFunc, id, role string) *httptest.ResponseRecorder {
	t.Helper()
	return getIssueDetailAs(t, h, id, role, 42)
}

// getIssueDetailAs fetches the detail page as a user with the given role
// and id, so the tests can tell the responsible's view from another's.
func getIssueDetailAs(t *testing.T, h http.HandlerFunc, id, role string, userID int64) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("GET", "/issues/"+id, nil)
	req.SetPathValue("id", id)
	req = req.WithContext(auth.ContextWithClaims(req.Context(),
		&auth.Claims{UserID: userID, TenantID: 1, Role: role}))
	rec := httptest.NewRecorder()
	h(rec, req)
	return rec
}

// TestIssueCreate_DefaultsAssigneeToCreator confirms a new issue is born
// already assigned to the user who reported it (option A: the creator is
// the initial assignee).
func TestIssueCreate_DefaultsAssigneeToCreator(t *testing.T) {
	var created map[string]any
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v2/fsm/def": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"definitions": []map[string]any{{"id": float64(1), "name": "seam_issue_lifecycle"}}})
		},
		"POST /api/v2/fsm/machine": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1), "state": "reported"})
		},
		"POST /api/v1/issues": func(w http.ResponseWriter, r *http.Request) {
			json.NewDecoder(r.Body).Decode(&created)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1)})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	form := url.Values{"title": {"Leaking valve"}, "asset_id": {"7"}}
	req := httptest.NewRequest("POST", "/issues", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req = req.WithContext(auth.ContextWithClaims(req.Context(),
		&auth.Claims{UserID: 42, TenantID: 1, Role: "manager"}))
	rec := httptest.NewRecorder()
	h.IssueCreate(rec, req)

	assertRedirectsTo(t, rec, "/issues/1")
	if created == nil {
		t.Fatal("xolu.Create for issues was never called")
	}
	if created["assignee"] != 42.0 {
		t.Errorf("expected assignee=42 (session user), got %v", created["assignee"])
	}
}

// TestIssueAssign_ReportedFiresTriage confirms that assigning an issue
// that is still in "reported" also walks the FSM with input "triage", and
// that both the new state and the assignee are written to the entity.
func TestIssueAssign_ReportedFiresTriage(t *testing.T) {
	var walkInput string
	var patched map[string]any
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1), "title": "Leaking valve", "state": "reported", "machine_id": float64(1)})
		},
		"POST /api/v2/fsm/machine/1/walk": func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Input string `json:"input"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			walkInput = body.Input
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1), "previous": "reported", "current": "triaged", "terminal": false})
		},
		"PATCH /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			json.NewDecoder(r.Body).Decode(&patched)
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1)})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	rec := postIssueForm(t, h.IssueAssign, "1", "/issues/1/assign", url.Values{"assignee": {"7"}}, "admin")
	assertRedirectsTo(t, rec, "/issues/1")
	if walkInput != "triage" {
		t.Errorf("expected walk input %q, got %q", "triage", walkInput)
	}
	if patched == nil {
		t.Fatal("xolu.Patch for issues was never called")
	}
	if patched["assignee"] != 7.0 {
		t.Errorf("expected assignee=7, got %v", patched["assignee"])
	}
	if patched["state"] != "triaged" {
		t.Errorf("expected state=%q after triage, got %v", "triaged", patched["state"])
	}
}

// TestIssueAssign_NonReportedOnlyRewritesAssignee confirms that assigning
// an issue in a non-terminal state other than "reported" only rewrites the
// assignee -- the FSM is left alone.
func TestIssueAssign_NonReportedOnlyRewritesAssignee(t *testing.T) {
	var walkInput string
	var patched map[string]any
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1), "title": "Leaking valve", "state": "triaged", "machine_id": float64(1)})
		},
		"POST /api/v2/fsm/machine/1/walk": func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Input string `json:"input"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			walkInput = body.Input
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"current": "triaged"})
		},
		"PATCH /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			json.NewDecoder(r.Body).Decode(&patched)
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1)})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	rec := postIssueForm(t, h.IssueAssign, "1", "/issues/1/assign", url.Values{"assignee": {"7"}}, "admin")
	assertRedirectsTo(t, rec, "/issues/1")
	if walkInput != "" {
		t.Errorf("expected no FSM walk for a triaged issue, got input %q", walkInput)
	}
	if patched == nil {
		t.Fatal("xolu.Patch for issues was never called")
	}
	if patched["assignee"] != 7.0 {
		t.Errorf("expected assignee=7, got %v", patched["assignee"])
	}
	if _, ok := patched["state"]; ok {
		t.Errorf("expected no state rewrite outside reported, got %v", patched["state"])
	}
}

// TestIssueAssign_TerminalRefused confirms a closed issue cannot be
// assigned: the FSM and the entity are both left untouched.
func TestIssueAssign_TerminalRefused(t *testing.T) {
	var walked, patched bool
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1), "title": "Leaking valve", "state": "closed", "machine_id": float64(1)})
		},
		"POST /api/v2/fsm/machine/1/walk": func(w http.ResponseWriter, r *http.Request) {
			walked = true
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"current": "closed"})
		},
		"PATCH /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			patched = true
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1)})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	rec := postIssueForm(t, h.IssueAssign, "1", "/issues/1/assign", url.Values{"assignee": {"7"}}, "admin")
	if walked {
		t.Error("expected no FSM walk for a closed issue")
	}
	if patched {
		t.Error("expected no entity patch for a closed issue")
	}
	if rec.Code == http.StatusSeeOther {
		t.Errorf("expected the assign page to re-render with an error, got redirect to %q", rec.Header().Get("Location"))
	}
}

// TestIssueAssign_RequiresAssignee confirms the assignee is mandatory:
// a submission without one re-renders with an error and never writes.
func TestIssueAssign_RequiresAssignee(t *testing.T) {
	var patched bool
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1), "title": "Leaking valve", "state": "reported", "machine_id": float64(1)})
		},
		"PATCH /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			patched = true
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1)})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	rec := postIssueForm(t, h.IssueAssign, "1", "/issues/1/assign", url.Values{"assignee": {""}}, "admin")
	if patched {
		t.Error("expected no entity patch when the assignee is missing")
	}
	if rec.Code == http.StatusSeeOther {
		t.Errorf("expected the assign page to re-render with an error, got redirect to %q", rec.Header().Get("Location"))
	}
}

// TestIssueDetail_ShowsAssigneeName confirms the issue detail page shows
// the resolved name of the assignee.
func TestIssueDetail_ShowsAssigneeName(t *testing.T) {
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1), "title": "Leaking valve", "state": "reported", "machine_id": float64(1), "assignee": float64(9)})
		},
		"GET /api/v1/users/9": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(9), "name": "Ada Lovelace"})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	req := httptest.NewRequest("GET", "/issues/1", nil)
	req.SetPathValue("id", "1")
	rec := httptest.NewRecorder()
	h.IssueDetail(rec, req)

	if body := rec.Body.String(); !strings.Contains(body, "Ada Lovelace") {
		t.Errorf("expected the assignee name in the detail page")
	}
}

// TestIssueAssignRoutes_Register confirms the assign routes are mounted
// alongside the rest of the issue routes.
func TestIssueAssignRoutes_Register(t *testing.T) {
	router, _ := buildRoutingTestRouter(t, true, true)
	mux := http.NewServeMux()
	router.MountIssuesRoutes(mux)
}

// --- Start from triaged, admin-only assign, frozen responsible ---

// TestIssueStart_TriagedToInProgress confirms a triaged issue can be
// started: the detail page only offered the start action in "reported", so
// an issue that had already been triaged (assigning someone fires the
// triage) had no way forward.
func TestIssueStart_TriagedToInProgress(t *testing.T) {
	var walkInput string
	var patched map[string]any
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1), "title": "Leaking valve", "state": "triaged", "machine_id": float64(1)})
		},
		"POST /api/v2/fsm/machine/1/walk": func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Input string `json:"input"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			walkInput = body.Input
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"previous": "triaged", "current": "in_progress", "terminal": false})
		},
		"PATCH /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			json.NewDecoder(r.Body).Decode(&patched)
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1)})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	rec := postIssueForm(t, h.IssueStart, "1", "/issues/1/start", url.Values{}, "admin")
	assertRedirectsTo(t, rec, "/issues/1")
	if walkInput != "start" {
		t.Errorf("expected walk input %q, got %q", "start", walkInput)
	}
	if patched == nil {
		t.Fatal("xolu.Patch for issues was never called")
	}
	if patched["state"] != "in_progress" {
		t.Errorf("expected state=%q, got %v", "in_progress", patched["state"])
	}
}

// TestIssueDetail_TriagedShowsStartAction confirms the detail page of a
// triaged issue offers the start action.
func TestIssueDetail_TriagedShowsStartAction(t *testing.T) {
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1), "title": "Leaking valve", "state": "triaged", "machine_id": float64(1), "assignee": float64(9)})
		},
		"GET /api/v1/users/9": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(9), "name": "Ada Lovelace"})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	rec := getIssueDetail(t, h.IssueDetail, "1", "admin")
	body := rec.Body.String()
	if !strings.Contains(body, "/issues/1/start") {
		t.Error("expected the start action to be offered for a triaged issue")
	}
	if !strings.Contains(body, "issues.action.start") {
		t.Error("expected the start action's label to come from t()")
	}
}

// TestIssueDetail_AdminSeesAssignAction confirms an admin is offered the
// assign action while the issue can still be reassigned.
func TestIssueDetail_AdminSeesAssignAction(t *testing.T) {
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1), "title": "Leaking valve", "state": "reported", "machine_id": float64(1), "assignee": float64(9)})
		},
		"GET /api/v1/users/9": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(9), "name": "Ada Lovelace"})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	rec := getIssueDetail(t, h.IssueDetail, "1", "admin")
	if !strings.Contains(rec.Body.String(), "/issues/1/assign") {
		t.Error("expected an admin to be offered the assign action")
	}
}

// TestIssueDetail_NonAdminHidesAssignAction confirms the assign action is
// not offered to users who are not admins: assigning a responsible is an
// administrative action.
func TestIssueDetail_NonAdminHidesAssignAction(t *testing.T) {
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1), "title": "Leaking valve", "state": "reported", "machine_id": float64(1), "assignee": float64(9)})
		},
		"GET /api/v1/users/9": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(9), "name": "Ada Lovelace"})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	rec := getIssueDetail(t, h.IssueDetail, "1", "operator")
	if strings.Contains(rec.Body.String(), "/issues/1/assign") {
		t.Error("expected the assign action to be hidden from a non-admin")
	}
}

// TestIssueDetail_AssignActionHiddenOnceStarted confirms the assign action
// disappears once the issue is started: from then on the responsible is
// frozen.
func TestIssueDetail_AssignActionHiddenOnceStarted(t *testing.T) {
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1), "title": "Leaking valve", "state": "in_progress", "machine_id": float64(1), "assignee": float64(9)})
		},
		"GET /api/v1/users/9": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(9), "name": "Ada Lovelace"})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	rec := getIssueDetail(t, h.IssueDetail, "1", "admin")
	if strings.Contains(rec.Body.String(), "/issues/1/assign") {
		t.Error("expected the assign action to be hidden once the issue is started")
	}
}

// TestIssueAssign_NonAdminRefused confirms a user who is not an admin
// cannot assign: the submission is refused with a 403 and neither the FSM
// nor the entity are touched.
func TestIssueAssign_NonAdminRefused(t *testing.T) {
	var walked, patched bool
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1), "title": "Leaking valve", "state": "reported", "machine_id": float64(1)})
		},
		"POST /api/v2/fsm/machine/1/walk": func(w http.ResponseWriter, r *http.Request) {
			walked = true
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"current": "triaged"})
		},
		"PATCH /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			patched = true
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1)})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	rec := postIssueForm(t, h.IssueAssign, "1", "/issues/1/assign", url.Values{"assignee": {"7"}}, "operator")
	if rec.Code != http.StatusForbidden {
		t.Errorf("expected 403 for a non-admin, got %d", rec.Code)
	}
	if walked {
		t.Error("expected no FSM walk for a non-admin")
	}
	if patched {
		t.Error("expected no entity patch for a non-admin")
	}
}

// TestIssueAssign_LockedOnceStarted confirms the responsible is frozen once
// the issue is started: the submission is refused and nothing is written.
func TestIssueAssign_LockedOnceStarted(t *testing.T) {
	var walked, patched bool
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1), "title": "Leaking valve", "state": "in_progress", "machine_id": float64(1), "assignee": float64(9)})
		},
		"POST /api/v2/fsm/machine/1/walk": func(w http.ResponseWriter, r *http.Request) {
			walked = true
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"current": "in_progress"})
		},
		"PATCH /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			patched = true
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1)})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	rec := postIssueForm(t, h.IssueAssign, "1", "/issues/1/assign", url.Values{"assignee": {"7"}}, "admin")
	if walked {
		t.Error("expected no FSM walk for a started issue")
	}
	if patched {
		t.Error("expected no entity patch for a started issue")
	}
	if rec.Code == http.StatusSeeOther {
		t.Errorf("expected the assign page to re-render with an error, got redirect to %q", rec.Header().Get("Location"))
	}
	if !strings.Contains(rec.Body.String(), "issues.assign.error.locked") {
		t.Error("expected the frozen-responsible error to be shown")
	}
}

// TestIssueAssignForm_NonAdminRefused confirms the assign page itself is
// not reachable for a user who is not an admin.
func TestIssueAssignForm_NonAdminRefused(t *testing.T) {
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1), "title": "Leaking valve", "state": "reported", "machine_id": float64(1)})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	req := httptest.NewRequest("GET", "/issues/1/assign", nil)
	req.SetPathValue("id", "1")
	req = req.WithContext(auth.ContextWithClaims(req.Context(),
		&auth.Claims{UserID: 42, TenantID: 1, Role: "operator"}))
	rec := httptest.NewRecorder()
	h.IssueAssignFormPage(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Errorf("expected 403 for a non-admin, got %d", rec.Code)
	}
}

// TestIssueAssignForm_LockedOnceStarted confirms the assign page is
// read-only once the issue is started: the reason is shown and no form is
// offered.
func TestIssueAssignForm_LockedOnceStarted(t *testing.T) {
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1), "title": "Leaking valve", "state": "in_progress", "machine_id": float64(1), "assignee": float64(9)})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	req := httptest.NewRequest("GET", "/issues/1/assign", nil)
	req.SetPathValue("id", "1")
	req = req.WithContext(auth.ContextWithClaims(req.Context(),
		&auth.Claims{UserID: 42, TenantID: 1, Role: "admin"}))
	rec := httptest.NewRecorder()
	h.IssueAssignFormPage(rec, req)

	body := rec.Body.String()
	if !strings.Contains(body, "issues.assign.error.locked") {
		t.Error("expected the frozen-responsible reason to be shown")
	}
	if strings.Contains(body, `name="assignee"`) {
		t.Error("expected no form to be offered for a started issue")
	}
}

// TestIssuesList_ShowsAssignee confirms the list shows who is responsible
// for each issue, resolving the names with a single query.
func TestIssuesList_ShowsAssignee(t *testing.T) {
	var usersQuery string
	server := mockOLU(t, map[string]http.HandlerFunc{
		"POST /api/v1/oql/query": func(w http.ResponseWriter, r *http.Request) {
			templateOQL(w, r, func(q string) []map[string]any {
				if strings.Contains(q, "GROUP BY state") {
					return []map[string]any{}
				}
				if strings.Contains(q, "FROM users") {
					usersQuery = q
					return []map[string]any{
						{"id": float64(9), "name": "Ada Lovelace", "email": "ada@example.com"},
					}
				}
				return []map[string]any{
					{"id": float64(1), "title": "Leaking valve", "state": "reported", "assignee": float64(9)},
				}
			})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	req := httptest.NewRequest("GET", "/issues", nil)
	rec := httptest.NewRecorder()
	h.IssuesList(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Ada Lovelace") {
		t.Error("expected the assignee name in the list row")
	}
	if !strings.Contains(body, "issues.assignee") {
		t.Error("expected the assignee label to come from t()")
	}
	if !strings.Contains(usersQuery, "id IN (9)") {
		t.Errorf("expected the assignees to be resolved in one query, got %q", usersQuery)
	}
}

// --- The responsible owns the lifecycle actions ---

// TestIssueStart_AssigneeCanStart confirms the issue's responsible can start
// it: the lifecycle actions belong to the person the issue was handed to.
func TestIssueStart_AssigneeCanStart(t *testing.T) {
	var walkInput string
	var patched map[string]any
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1), "title": "Leaking valve", "state": "triaged", "machine_id": float64(1), "assignee": float64(42)})
		},
		"POST /api/v2/fsm/machine/1/walk": func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Input string `json:"input"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			walkInput = body.Input
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"previous": "triaged", "current": "in_progress", "terminal": false})
		},
		"PATCH /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			json.NewDecoder(r.Body).Decode(&patched)
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1)})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	rec := postIssueFormAs(t, h.IssueStart, "1", "/issues/1/start", url.Values{}, "operator", 42)
	assertRedirectsTo(t, rec, "/issues/1")
	if walkInput != "start" {
		t.Errorf("expected walk input %q, got %q", "start", walkInput)
	}
	if patched == nil {
		t.Fatal("xolu.Patch for issues was never called")
	}
	if patched["state"] != "in_progress" {
		t.Errorf("expected state=%q, got %v", "in_progress", patched["state"])
	}
}

// TestIssueLifecycle_NotAssigneeRefused confirms that a user who is not the
// issue's responsible can neither start, resolve, close nor reject it: the
// issue was handed to somebody else, so the lifecycle is not theirs to run.
func TestIssueLifecycle_NotAssigneeRefused(t *testing.T) {
	cases := []struct {
		name    string
		handler func(h *UIHandler) http.HandlerFunc
		target  string
		fields  url.Values
	}{
		{"start", func(h *UIHandler) http.HandlerFunc { return h.IssueStart }, "/issues/1/start", url.Values{}},
		{"resolve", func(h *UIHandler) http.HandlerFunc { return h.IssueResolve }, "/issues/1/resolve", url.Values{}},
		{"close", func(h *UIHandler) http.HandlerFunc { return h.IssueClose }, "/issues/1/close", url.Values{}},
		{"reject", func(h *UIHandler) http.HandlerFunc { return h.IssueReject }, "/issues/1/reject", url.Values{"motivo": {"not a real issue"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			walked := false
			patched := false
			server := mockOLU(t, map[string]http.HandlerFunc{
				"GET /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					json.NewEncoder(w).Encode(map[string]any{"id": float64(1), "title": "Leaking valve", "state": "in_progress", "machine_id": float64(1), "assignee": float64(9)})
				},
				"POST /api/v2/fsm/machine/1/walk": func(w http.ResponseWriter, r *http.Request) {
					walked = true
					w.Header().Set("Content-Type", "application/json")
					json.NewEncoder(w).Encode(map[string]any{"previous": "in_progress", "current": "resolved", "terminal": false})
				},
				"PATCH /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
					patched = true
					w.Header().Set("Content-Type", "application/json")
					json.NewEncoder(w).Encode(map[string]any{"id": float64(1)})
				},
			})
			defer server.Close()
			h := newHandler(t, server)

			rec := postIssueFormAs(t, tc.handler(h), "1", tc.target, tc.fields, "operator", 42)
			if rec.Code != http.StatusForbidden {
				t.Errorf("expected 403 for a user who is not the responsible, got %d", rec.Code)
			}
			if walked {
				t.Error("expected the FSM not to be walked")
			}
			if patched {
				t.Error("expected the entity not to be patched")
			}
		})
	}
}

// TestIssueRejectForm_NotAssigneeRefused confirms the reject form is not
// offered to a user who is not the issue's responsible.
func TestIssueRejectForm_NotAssigneeRefused(t *testing.T) {
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1), "title": "Leaking valve", "state": "in_progress", "machine_id": float64(1), "assignee": float64(9)})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	req := httptest.NewRequest("GET", "/issues/1/reject", nil)
	req.SetPathValue("id", "1")
	req = req.WithContext(auth.ContextWithClaims(req.Context(),
		&auth.Claims{UserID: 42, TenantID: 1, Role: "operator"}))
	rec := httptest.NewRecorder()
	h.IssueRejectFormPage(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Errorf("expected 403 for a user who is not the responsible, got %d", rec.Code)
	}
}

// TestIssueDetail_AssigneeSeesActions confirms the responsible is offered the
// lifecycle actions of their issue.
func TestIssueDetail_AssigneeSeesActions(t *testing.T) {
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1), "title": "Leaking valve", "state": "triaged", "machine_id": float64(1), "assignee": float64(42)})
		},
		"GET /api/v1/users/42": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(42), "name": "Ada Lovelace"})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	rec := getIssueDetailAs(t, h.IssueDetail, "1", "operator", 42)
	body := rec.Body.String()
	if !strings.Contains(body, "/issues/1/start") {
		t.Error("expected the responsible to be offered the start action")
	}
	if !strings.Contains(body, "/issues/1/reject") {
		t.Error("expected the responsible to be offered the reject action")
	}
}

// TestIssueDetail_OtherUserHidesActions confirms a user who is not the
// issue's responsible is offered no lifecycle action at all.
func TestIssueDetail_OtherUserHidesActions(t *testing.T) {
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1), "title": "Leaking valve", "state": "triaged", "machine_id": float64(1), "assignee": float64(9)})
		},
		"GET /api/v1/users/9": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(9), "name": "Grace Hopper"})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	rec := getIssueDetailAs(t, h.IssueDetail, "1", "operator", 42)
	body := rec.Body.String()
	if strings.Contains(body, "/issues/1/start") {
		t.Error("expected the start action to be hidden from a user who is not the responsible")
	}
	if strings.Contains(body, "/issues/1/reject") {
		t.Error("expected the reject action to be hidden from a user who is not the responsible")
	}
}

// TestIssueDetail_AdminKeepsActions confirms an admin keeps the lifecycle
// actions even when the issue was handed to somebody else: admins keep the
// last word, so an issue whose responsible never acts does not get stuck.
func TestIssueDetail_AdminKeepsActions(t *testing.T) {
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1), "title": "Leaking valve", "state": "triaged", "machine_id": float64(1), "assignee": float64(9)})
		},
		"GET /api/v1/users/9": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(9), "name": "Grace Hopper"})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	rec := getIssueDetailAs(t, h.IssueDetail, "1", "admin", 42)
	if !strings.Contains(rec.Body.String(), "/issues/1/start") {
		t.Error("expected an admin to keep the start action")
	}
}

// TestIssueStart_WithoutAssigneeAnyoneCan confirms an issue without a
// responsible is not stuck: anybody with access can still run its lifecycle.
func TestIssueStart_WithoutAssigneeAnyoneCan(t *testing.T) {
	walked := false
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1), "title": "Leaking valve", "state": "triaged", "machine_id": float64(1)})
		},
		"POST /api/v2/fsm/machine/1/walk": func(w http.ResponseWriter, r *http.Request) {
			walked = true
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"previous": "triaged", "current": "in_progress", "terminal": false})
		},
		"PATCH /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1)})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	rec := postIssueFormAs(t, h.IssueStart, "1", "/issues/1/start", url.Values{}, "operator", 42)
	assertRedirectsTo(t, rec, "/issues/1")
	if !walked {
		t.Error("expected an issue without a responsible to be startable by anybody")
	}
}

// TestIssueDetail_ShowsTemplatePhotos confirms the detail page reads the
// seam_media_items rows of the issue and renders them as a gallery, only in
// the internal detail (the public tracking page stays photo-free).
func TestIssueDetail_ShowsTemplatePhotos(t *testing.T) {
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{
				"id": float64(1), "title": "Pump leaking", "template_id": float64(9),
				"form_data": map[string]any{"serial_no": "SN-1"},
			})
		},
		"GET /api/v1/issue_templates/9": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(photoTemplateRow())
		},
		"POST /api/v1/oql": func(w http.ResponseWriter, r *http.Request) {
			templateOQL(w, r, func(query string) []map[string]any {
				if !strings.Contains(query, issuePhotosEntity) {
					return nil
				}
				return []map[string]any{{
					"id": float64(77), "owner_type": issuePhotoOwnerType, "owner_id": float64(1),
					"owner_field": "photo", "blob_key": "issue-1-photo-abc", "content_type": "image/png",
					"size_bytes": float64(12), "position": float64(0),
				}}
			})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	req := httptest.NewRequest("GET", "/issues/1", nil)
	req.SetPathValue("id", "1")
	rec := httptest.NewRecorder()
	h.IssueDetail(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "/gallery/blob?key=issue-1-photo-abc") {
		t.Error("expected the detail page to link the stored photo through the blob proxy")
	}
	if strings.Contains(body, "SN-1") == false {
		t.Error("expected the text field of the same template to keep rendering")
	}
}

func TestIssueHold_TriagedToOnHold(t *testing.T) {
	var walkInput string
	var patchedState string
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1), "title": "Broken", "state": "triaged", "machine_id": float64(1)})
		},
		"POST /api/v2/fsm/machine/1/walk": func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Input string `json:"input"`
			}
			json.NewDecoder(r.Body).Decode(&body)
			walkInput = body.Input
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"previous": "triaged", "current": "on_hold", "terminal": false})
		},
		"PATCH /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			patchedState = toString(body["state"])
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1)})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	req := httptest.NewRequest("POST", "/issues/1/hold", nil)
	req.SetPathValue("id", "1")
	req = req.WithContext(auth.ContextWithClaims(req.Context(),
		&auth.Claims{UserID: 42, TenantID: 1, Role: "operator"}))
	rec := httptest.NewRecorder()
	h.IssueHold(rec, req)

	assertRedirectsTo(t, rec, "/issues/1")
	if walkInput != "hold" {
		t.Errorf("expected walk input 'hold', got %q", walkInput)
	}
	if patchedState != "on_hold" {
		t.Errorf("expected state 'on_hold', got %q", patchedState)
	}
}

func TestIssueResume_OnHoldToInProgress(t *testing.T) {
	var walkInput string
	var patchedState string
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1), "title": "Broken", "state": "on_hold", "machine_id": float64(1)})
		},
		"POST /api/v2/fsm/machine/1/walk": func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Input string `json:"input"`
			}
			json.NewDecoder(r.Body).Decode(&body)
			walkInput = body.Input
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"previous": "on_hold", "current": "in_progress", "terminal": false})
		},
		"PATCH /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			patchedState = toString(body["state"])
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1)})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	req := httptest.NewRequest("POST", "/issues/1/resume", nil)
	req.SetPathValue("id", "1")
	req = req.WithContext(auth.ContextWithClaims(req.Context(),
		&auth.Claims{UserID: 42, TenantID: 1, Role: "operator"}))
	rec := httptest.NewRecorder()
	h.IssueResume(rec, req)

	assertRedirectsTo(t, rec, "/issues/1")
	if walkInput != "resume" {
		t.Errorf("expected walk input 'resume', got %q", walkInput)
	}
	if patchedState != "in_progress" {
		t.Errorf("expected state 'in_progress', got %q", patchedState)
	}
}

func TestIssueMerge_WalksWithCanonicalID(t *testing.T) {
	var walkCalled bool
	var walkBody struct {
		Input   string                 `json:"input"`
		Payload map[string]interface{} `json:"payload"`
	}
	var patched map[string]any
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1), "title": "Duplicate report", "state": "reported", "machine_id": float64(1), "assignee": float64(42)})
		},
		"GET /api/v1/issues/2": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(2), "title": "Original report", "state": "triaged", "machine_id": float64(2)})
		},
		"POST /api/v2/fsm/machine/1/walk": func(w http.ResponseWriter, r *http.Request) {
			walkCalled = true
			json.NewDecoder(r.Body).Decode(&walkBody)
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"previous": "reported", "current": "duplicate", "terminal": true})
		},
		"PATCH /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			json.NewDecoder(r.Body).Decode(&patched)
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1)})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	form := url.Values{"canonical_id": {"2"}}
	req := httptest.NewRequest("POST", "/issues/1/merge", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetPathValue("id", "1")
	req = req.WithContext(auth.ContextWithClaims(req.Context(),
		&auth.Claims{UserID: 42, TenantID: 1, Role: "operator"}))
	rec := httptest.NewRecorder()
	h.IssueMerge(rec, req)

	assertRedirectsTo(t, rec, "/issues/1")
	if !walkCalled {
		t.Fatal("expected the merge to walk the FSM")
	}
	if walkBody.Input != "merge" {
		t.Errorf("expected walk input 'merge', got %q", walkBody.Input)
	}
	if walkBody.Payload["canonical_id"] != float64(2) {
		t.Errorf("expected payload.canonical_id=2, got %v", walkBody.Payload["canonical_id"])
	}
	if walkBody.Payload["actor"] != float64(42) {
		t.Errorf("expected payload.actor=42, got %v", walkBody.Payload["actor"])
	}
	if patched["state"] != "duplicate" {
		t.Errorf("expected state 'duplicate', got %v", patched)
	}
}

func TestIssueMergeRefusalKeys(t *testing.T) {
	valid := Issue{ID: 1, State: "in_progress"}
	cases := []struct {
		name string
		got  string
		want string
	}{
		{"child", issueMergeRefusalKey(Issue{ID: 1, MasterID: 9, State: "in_progress"}, false), "issues.merge.error.child"},
		{"case", issueMergeRefusalKey(valid, true), "issues.merge.error.has_children"},
		{"terminal", issueMergeRefusalKey(Issue{ID: 1, State: "closed"}, false), "issues.merge.error.state_invalid"},
		{"on_hold", issueMergeRefusalKey(Issue{ID: 1, State: "on_hold"}, false), "issues.merge.error.state_invalid"},
		{"valid", issueMergeRefusalKey(valid, false), ""},
	}
	for _, tc := range cases {
		if tc.got != tc.want {
			t.Errorf("%s: expected %q, got %q", tc.name, tc.want, tc.got)
		}
	}
}

func TestIssueMergeCanonicalRefusalKeys(t *testing.T) {
	open := &Issue{ID: 2, State: "reported"}
	terminal := &Issue{ID: 2, State: "closed"}
	child := &Issue{ID: 2, MasterID: 9, State: "reported"}
	caseIssue := &Issue{ID: 2, State: "reported"}
	cases := []struct {
		name string
		got  string
		want string
	}{
		{"missing_id", issueMergeCanonicalRefusalKey(1, 0, nil, false), "issues.merge.error.canonical_required"},
		{"self", issueMergeCanonicalRefusalKey(1, 1, &Issue{ID: 1, State: "reported"}, false), "issues.merge.error.self"},
		{"not_found", issueMergeCanonicalRefusalKey(1, 2, nil, false), "issues.merge.error.not_found"},
		{"terminal", issueMergeCanonicalRefusalKey(1, 2, terminal, false), "issues.merge.error.terminal"},
		{"child", issueMergeCanonicalRefusalKey(1, 2, child, false), "issues.merge.error.group"},
		{"case", issueMergeCanonicalRefusalKey(1, 2, caseIssue, true), "issues.merge.error.group"},
		{"valid", issueMergeCanonicalRefusalKey(1, 2, open, false), ""},
	}
	for _, tc := range cases {
		if tc.got != tc.want {
			t.Errorf("%s: expected %q, got %q", tc.name, tc.want, tc.got)
		}
	}
}

func TestIssueMerge_NotResponsibleRefused(t *testing.T) {
	var walkCalled bool
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1), "title": "Broken", "state": "reported", "machine_id": float64(1), "assignee": float64(7)})
		},
		"POST /api/v2/fsm/machine/1/walk": func(w http.ResponseWriter, r *http.Request) {
			walkCalled = true
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	form := url.Values{"canonical_id": {"2"}}
	req := httptest.NewRequest("POST", "/issues/1/merge", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetPathValue("id", "1")
	req = req.WithContext(auth.ContextWithClaims(req.Context(),
		&auth.Claims{UserID: 42, TenantID: 1, Role: "operator"}))
	rec := httptest.NewRecorder()
	h.IssueMerge(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Errorf("expected 403 for a non-responsible operator, got %d", rec.Code)
	}
	if walkCalled {
		t.Error("expected no FSM walk when the user may not act on the issue")
	}
}

func TestPickerSearch_IssuesEntity(t *testing.T) {
	server := mockOLU(t, map[string]http.HandlerFunc{
		"POST /api/v1/oql/query": func(w http.ResponseWriter, r *http.Request) {
			templateOQL(w, r, func(q string) []map[string]any {
				if !strings.Contains(q, "FROM issues") {
					return nil
				}
				return []map[string]any{{"id": float64(2), "title": "Broken pump"}}
			})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	req := httptest.NewRequest("GET", "/picker/search?entity=entity:issues&q=pump", nil)
	rec := httptest.NewRecorder()
	h.PickerSearch(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 from the issues picker, got %d: %s", rec.Code, rec.Body.String())
	}
	var results []pickerSearchResult
	if err := json.Unmarshal(rec.Body.Bytes(), &results); err != nil {
		t.Fatalf("could not decode picker results: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("expected one picker result, got %d", len(results))
	}
	if results[0].ID != 2 || results[0].Label != "#2 — Broken pump" {
		t.Errorf("unexpected picker result: %+v", results[0])
	}
}

// TestIssueStart_QRWithoutAssigneeRefused keeps an anonymous report unowned
// until an admin assigns someone: not even an admin may start it before then.
func TestIssueStart_QRWithoutAssigneeRefused(t *testing.T) {
	walked := false
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{
				"id": float64(1), "title": "Leaking valve", "state": "triaged",
				"channel": "qr", "machine_id": float64(1),
			})
		},
		"POST /api/v2/fsm/machine/1/walk": func(w http.ResponseWriter, r *http.Request) {
			walked = true
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"previous": "triaged", "current": "in_progress", "terminal": false})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	rec := postIssueFormAs(t, h.IssueStart, "1", "/issues/1/start", url.Values{}, "admin", 42)
	if rec.Code != http.StatusForbidden {
		t.Errorf("expected 403, got %d", rec.Code)
	}
	if walked {
		t.Error("a QR report without assignee must not be started")
	}
}

// TestIssueReject_QRWithoutAssigneeAdminAllowed lets an admin discard an
// anonymous report directly: assigning an owner just to reject it was the
// only way to clear spam. Start stays locked (see the test above).
func TestIssueReject_QRWithoutAssigneeAdminAllowed(t *testing.T) {
	walked := false
	var patched map[string]any
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{
				"id": float64(1), "title": "Spam", "state": "reported",
				"channel": "qr", "machine_id": float64(1),
			})
		},
		"POST /api/v2/fsm/machine/1/walk": func(w http.ResponseWriter, r *http.Request) {
			walked = true
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"previous": "reported", "current": "rejected", "terminal": true})
		},
		"PATCH /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			json.NewDecoder(r.Body).Decode(&patched)
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": float64(1)})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	rec := postIssueFormAs(t, h.IssueReject, "1", "/issues/1/reject", url.Values{"motivo": {"spam"}}, "admin", 42)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected redirect after rejecting, got %d: %s", rec.Code, rec.Body.String())
	}
	if !walked {
		t.Error("the FSM must be walked to rejected")
	}
	if patched["state"] != "rejected" || patched["reject_reason"] != "spam" {
		t.Errorf("expected rejected state and reason, got %v", patched)
	}
}

// TestIssueDetail_QRWithoutAssigneeRejectVisibility offers the reject action
// to an admin but not to a regular operator, matching who may assign it.
func TestIssueDetail_QRWithoutAssigneeRejectVisibility(t *testing.T) {
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{
				"id": float64(1), "title": "Spam", "state": "reported",
				"channel": "qr", "machine_id": float64(1),
			})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	admin := getIssueDetailAs(t, h.IssueDetail, "1", "admin", 42).Body.String()
	if !strings.Contains(admin, "/issues/1/reject") {
		t.Error("an admin must be able to reject an unassigned anonymous report")
	}
	if strings.Contains(admin, "/issues/1/start") {
		t.Error("the start action must stay locked until assignment")
	}
	if strings.Contains(admin, "issues.error.start_requires_assignee") {
		t.Error("the unassigned-report banner must not be repeated in the detail")
	}
	if strings.Contains(admin, "sm:ml-auto") {
		t.Error("the assign and reject actions must share one aligned action bar")
	}
	if assign, reject := strings.Index(admin, "/issues/1/assign"), strings.Index(admin, "/issues/1/reject"); assign < 0 || reject < 0 || assign > reject {
		t.Errorf("expected assign and reject together in that order, got indexes %d and %d", assign, reject)
	}
	operator := getIssueDetailAs(t, h.IssueDetail, "1", "operator", 7).Body.String()
	if strings.Contains(operator, "/issues/1/reject") {
		t.Error("a regular user must not reject a report owned by nobody")
	}
}

// TestIssueDetail_QRAnonymousShowsContact proves the detail reads the frozen
// contact answers instead of showing an invented reporter identity.
func TestIssueDetail_QRAnonymousShowsContact(t *testing.T) {
	server := mockOLU(t, map[string]http.HandlerFunc{
		"GET /api/v1/issues/1": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{
				"id": float64(1), "title": "Leaking valve", "state": "reported", "channel": "qr",
				"form_data": map[string]any{
					qrReportContactName:     "Ana Pérez",
					qrReportContactDocument: "ID-123",
					qrReportContactPhone:    "+57 300 1234567",
					qrReportContactEmail:    "ana@example.com",
				},
			})
		},
	})
	defer server.Close()
	h := newHandler(t, server)

	rec := getIssueDetailAs(t, h.IssueDetail, "1", "admin", 42)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"issues.reported_by.anonymous",
		"issues.detail.reporter_contact_title",
		"<details",
		"<summary",
		"Ana Pérez", "ID-123", "+57 300 1234567", "ana@example.com",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("expected the detail to contain %q", want)
		}
	}
	if strings.Contains(body, "qr.report.contact_title") {
		t.Error("the detail must not use the public form's contact label")
	}
	if strings.Contains(body, `open="open"`) {
		t.Error("the contact details must start collapsed")
	}
}

// TestIssueDetail_TerminalHidesSLA keeps resolved-time cards out of closed,
// rejected and duplicate issues: the clock no longer means anything there.
func TestIssueDetail_TerminalHidesSLA(t *testing.T) {
	tf := func(key string, args ...any) string { return key }
	data := IssueDetailData{Issue: Issue{
		Title:                    "Closed",
		State:                    "closed",
		SLAFirstResponseDeadline: "2030-01-01T00:00:00Z",
		SLAResolutionDeadline:    "2030-01-02T00:00:00Z",
		CreatedAt:                "2029-01-01T00:00:00Z",
	}}
	var buf bytes.Buffer
	if err := IssueDetailPage(data, tf)(&mi.Builder{}).Render(&buf); err != nil {
		t.Fatalf("render detail: %v", err)
	}
	for _, hidden := range []string{"issues.sla.first_response", "issues.sla.resolution"} {
		if strings.Contains(buf.String(), hidden) {
			t.Errorf("terminal issue must not render %q", hidden)
		}
	}
}

// TestIssueTemplateDetailPage_ShowsAssignedTemplateName refuses to leak the
// assignment's underscore key when a human-readable template name is known.
func TestIssueTemplateDetailPage_ShowsAssignedTemplateName(t *testing.T) {
	tf := func(key string, args ...any) string { return key }
	page := IssueTemplateDetailPage(IssueTemplateDetailData{
		Key:           "this_template",
		Name:          "This template",
		Version:       1,
		AssetTypes:    []TemplateAssetType{{ID: 1, Name: "Pump"}},
		Assigned:      map[int64]string{1: "other_template"},
		AssignedNames: map[string]string{"other_template": "Other Template"},
	}, tf)
	var buf bytes.Buffer
	if err := page(&mi.Builder{}).Render(&buf); err != nil {
		t.Fatalf("render template detail: %v", err)
	}
	if !strings.Contains(buf.String(), "issues.templates.assigned_other: Other Template") {
		t.Errorf("expected the assigned template name, got %q", buf.String())
	}
}

// TestIssueTemplateDetailPage_SLAIsReadableAndTranslated keeps the SLA table
// out of the old "one long sentence per cell" layout and never shows English
// duration words in a translated UI.
func TestIssueTemplateDetailPage_SLAIsReadableAndTranslated(t *testing.T) {
	tf := func(key string, args ...any) string {
		switch key {
		case "issues.templates.unit.hour":
			return "hora"
		case "issues.templates.unit.hours":
			return "horas"
		case "issues.templates.unit.day":
			return "día"
		case "issues.templates.unit.days":
			return "días"
		default:
			return key
		}
	}
	page := IssueTemplateDetailPage(IssueTemplateDetailData{
		Name: "Bomba",
		SLAConfig: map[string]map[string]int64{
			"first_response": {"critical": 120},
			"resolution":     {"critical": 1440},
		},
	}, tf)
	var buf bytes.Buffer
	if err := page(&mi.Builder{}).Render(&buf); err != nil {
		t.Fatalf("render template detail: %v", err)
	}
	body := buf.String()
	for _, want := range []string{"2 horas", "1 día", "8 horas", "3 días", "<thead", "issues.templates.sla_default_short"} {
		if !strings.Contains(body, want) {
			t.Errorf("expected the SLA table to contain %q", want)
		}
	}
	for _, stale := range []string{"1 h", "1 day", "1 min", "issues.templates.sla_use_defaults"} {
		if strings.Contains(body, stale) {
			t.Errorf("unexpected stale SLA text %q", stale)
		}
	}
}
