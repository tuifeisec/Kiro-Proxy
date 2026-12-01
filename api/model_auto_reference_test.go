package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"kiro-proxy/converter"
	"kiro-proxy/store"
)

func TestModelMutationsPreserveEnabledAutoRoutes(t *testing.T) {
	for _, tc := range []struct {
		name, method, wantError string
		group, legacy, override bool
		change                  func(*store.Model)
	}{
		{name: "disable direct target", method: http.MethodPut, wantError: "disabled model", change: func(m *store.Model) { m.Enabled = false }},
		{name: "delete direct target", method: http.MethodDelete, wantError: "unknown model"},
		{name: "incompatible reasoning capability", method: http.MethodPut, wantError: "reasoning_effort", change: func(m *store.Model) {
			m.SupportedReasoningEfforts = []string{"none"}
		}},
		{name: "delete last group candidate", method: http.MethodDelete, group: true, wantError: "no enabled candidates"},
		{name: "delete node override target", method: http.MethodDelete, override: true, wantError: "node_overrides[0].model_id"},
		{name: "disable legacy stage target", method: http.MethodPut, legacy: true, wantError: "stage_models.run", change: func(m *store.Model) { m.Enabled = false }},
		{name: "edit referenced model note", method: http.MethodPut, change: func(m *store.Model) { m.Note = "updated" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, server, r := newAutoRoutingAPITestServer(t)
			model := apiAutoRoutingModel("target", "upstream-target")
			if err := db.CreateModel(&model); err != nil {
				t.Fatal(err)
			}
			targetID := model.ID
			if tc.group {
				group := store.ModelGroup{ID: "auto-group", Name: "Auto group", Enabled: true,
					Members: []store.ModelGroupMember{{ModelID: model.ID, Priority: 1}}}
				if err := db.CreateModelGroup(&group); err != nil {
					t.Fatal(err)
				}
				targetID = group.ID
			}
			rawConfig := apiAutoRoutingV2Raw(targetID, "high")
			if tc.override {
				other := apiAutoRoutingModel("default-and-duties", "upstream-other")
				if err := db.CreateModel(&other); err != nil {
					t.Fatal(err)
				}
				config, err := store.ParseAutoRoutingConfig(apiAutoRoutingV2Raw(other.ID, "high"))
				if err != nil {
					t.Fatal(err)
				}
				config.NodeOverrides = []store.AutoNodeOverride{{NodePath: "work", ModelID: model.ID, ReasoningEffort: "max"}}
				raw, err := json.Marshal(config)
				if err != nil {
					t.Fatal(err)
				}
				rawConfig = string(raw)
			}
			if tc.legacy {
				legacy := `{"mode":"stage_fixed","enabled":true,"default_model_id":"target","stage_models":{"run":"target","plan":"target","implement":"target","review":"target","finalize":"target"}}`
				if err := db.SetSetting(store.AutoRoutingSetting, legacy); err != nil {
					t.Fatal(err)
				}
				r.Reload()
			} else {
				status, response := putAutoRoutingSettings(t, server.Handler(), map[string]string{store.AutoRoutingSetting: rawConfig})
				if status != http.StatusOK {
					t.Fatalf("save Auto policy: status=%d response=%v", status, response)
				}
			}
			assertAutoRoute := func(conversationID string) {
				t.Helper()
				conv := &converter.ParsedConversation{ModelID: "auto", ConversationID: conversationID, ContinuationStateKey: conversationID}
				if tc.override {
					conv.WorkflowNodePath = "work"
				}
				route, err := r.ResolveAuto(conv)
				if err != nil || route == nil || route.Model == nil || route.Model.ID != model.ID {
					t.Fatalf("resolve new Auto request: route=%+v error=%v", route, err)
				}
			}
			assertAutoRoute("before")
			raw, err := db.GetSetting(store.AutoRoutingSetting)
			if err != nil {
				t.Fatal(err)
			}
			updated := model
			if tc.change != nil {
				tc.change(&updated)
			}
			rec := mutateModelForAutoTest(t, server, tc.method, updated)
			if tc.wantError == "" {
				if rec.Code != http.StatusOK {
					t.Errorf("model mutation status=%d body=%s, want 200", rec.Code, rec.Body)
				}
			} else if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), tc.wantError) {
				t.Errorf("model mutation status=%d body=%s, want 409 containing %q", rec.Code, rec.Body, tc.wantError)
			}
			assertAutoRoute("after")
			if got, err := db.GetSetting(store.AutoRoutingSetting); err != nil || got != raw {
				t.Fatalf("Auto policy changed: %q, error=%v", got, err)
			}
			want := model
			if tc.wantError == "" {
				want = updated
			}
			got, err := db.GetModel(model.ID)
			if err != nil || got.Enabled != want.Enabled || got.Note != want.Note || len(got.SupportedReasoningEfforts) != len(want.SupportedReasoningEfforts) {
				t.Fatalf("stored model differs after mutation: %+v error=%v", got, err)
			}
		})
	}
}

func TestModelMutationsAllowRepairOfExistingAutoPolicy(t *testing.T) {
	db, server, r := newAutoRoutingAPITestServer(t)
	target := apiAutoRoutingModel("target", "upstream-target")
	repair := apiAutoRoutingModel("repair", "upstream-repair")
	repair.Enabled = false
	for _, model := range []*store.Model{&target, &repair} {
		if err := db.CreateModel(model); err != nil {
			t.Fatal(err)
		}
	}
	config, err := store.ParseAutoRoutingConfig(apiAutoRoutingV2Raw(target.ID, "high"))
	if err != nil {
		t.Fatal(err)
	}
	config.DefaultModelID = repair.ID
	config.NodeOverrides = []store.AutoNodeOverride{{NodePath: "work", ModelID: target.ID, ReasoningEffort: "max"}}
	raw, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetSetting(store.AutoRoutingSetting, string(raw)); err != nil {
		t.Fatal(err)
	}
	r.Reload()
	if r.StageRoutingEnabled() {
		t.Fatal("fixture should start with an invalid Auto policy")
	}
	if rec := mutateModelForAutoTest(t, server, http.MethodDelete, target); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "duty_models.") {
		t.Fatalf("delete still-valid duty target: status=%d body=%s", rec.Code, rec.Body)
	}
	target.Note = "ordinary edit"
	if rec := mutateModelForAutoTest(t, server, http.MethodPut, target); rec.Code != http.StatusOK {
		t.Fatalf("edit while existing Auto policy is invalid: status=%d body=%s", rec.Code, rec.Body)
	}
	repair.Enabled = true
	if rec := mutateModelForAutoTest(t, server, http.MethodPut, repair); rec.Code != http.StatusOK {
		t.Fatalf("repair by enabling default target: status=%d body=%s", rec.Code, rec.Body)
	}
	route, err := r.ResolveAuto(&converter.ParsedConversation{ModelID: "auto"})
	if err != nil || route == nil || route.Model == nil || route.Model.ID != repair.ID {
		t.Fatalf("repaired Auto route=%+v error=%v", route, err)
	}
}

func TestModelMutationsAllowRemovingTargetsOfDisabledAuto(t *testing.T) {
	db, server, _ := newAutoRoutingAPITestServer(t)
	model := apiAutoRoutingModel("unused", "upstream-unused")
	if err := db.CreateModel(&model); err != nil {
		t.Fatal(err)
	}
	raw := strings.Replace(apiAutoRoutingV2Raw(model.ID, "high"), `"enabled":true`, `"enabled":false`, 1)
	status, response := putAutoRoutingSettings(t, server.Handler(), map[string]string{store.AutoRoutingSetting: raw})
	if status != http.StatusOK {
		t.Fatalf("disable Auto: status=%d response=%v", status, response)
	}
	if rec := mutateModelForAutoTest(t, server, http.MethodDelete, model); rec.Code != http.StatusOK {
		t.Fatalf("delete target of disabled Auto: status=%d body=%s", rec.Code, rec.Body)
	}
}

func TestModelDeleteAndAutoSaveSerialize(t *testing.T) {
	for _, name := range []string{"delete-first", "save-first", "concurrent"} {
		t.Run(name, func(t *testing.T) {
			db, server, r := newAutoRoutingAPITestServer(t)
			model := apiAutoRoutingModel("target", "upstream-target")
			if err := db.CreateModel(&model); err != nil {
				t.Fatal(err)
			}
			body, err := json.Marshal(map[string]string{store.AutoRoutingSetting: apiAutoRoutingV2Raw(model.ID, "high")})
			if err != nil {
				t.Fatal(err)
			}
			saveReq := httptest.NewRequest(http.MethodPut, "/api/settings", bytes.NewReader(body))
			deleteReq := httptest.NewRequest(http.MethodDelete, "/api/models/"+model.ID, nil)
			saveRec, deleteRec := httptest.NewRecorder(), httptest.NewRecorder()
			switch name {
			case "delete-first":
				server.Handler().ServeHTTP(deleteRec, deleteReq)
				server.Handler().ServeHTTP(saveRec, saveReq)
			case "save-first":
				server.Handler().ServeHTTP(saveRec, saveReq)
				server.Handler().ServeHTTP(deleteRec, deleteReq)
			default:
				start := make(chan struct{})
				done := make(chan struct{}, 2)
				for rec, req := range map[*httptest.ResponseRecorder]*http.Request{saveRec: saveReq, deleteRec: deleteReq} {
					go func() {
						<-start
						server.Handler().ServeHTTP(rec, req)
						done <- struct{}{}
					}()
				}
				close(start)
				<-done
				<-done
			}
			switch {
			case saveRec.Code == http.StatusOK && deleteRec.Code == http.StatusConflict:
				if name == "delete-first" || !r.StageRoutingEnabled() {
					t.Fatal("saved Auto policy should win only if persisted before deletion")
				}
			case saveRec.Code == http.StatusBadRequest && deleteRec.Code == http.StatusOK:
				if name == "save-first" || r.StageRoutingEnabled() {
					t.Fatal("deletion should win only if persisted before saving Auto")
				}
			default:
				t.Fatalf("inconsistent model/Auto writes: save %d %s; delete %d %s", saveRec.Code, saveRec.Body, deleteRec.Code, deleteRec.Body)
			}
		})
	}
}

func mutateModelForAutoTest(t *testing.T, server *Server, method string, model store.Model) *httptest.ResponseRecorder {
	t.Helper()
	payload, err := json.Marshal(model)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(method, "/api/models/"+model.ID, bytes.NewReader(payload))
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)
	return rec
}
