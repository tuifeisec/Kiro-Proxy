package api

import (
	"net/http"
	"reflect"
	"testing"

	"kiro-proxy/store"
)

func newOrdinaryModelEditFixture(t *testing.T) (*store.DB, *Server, store.Model, store.Model) {
	t.Helper()
	db, server := newCredentialAPITestServer(t, nil)
	model := store.Model{
		ID: "required-fields", Name: "Synthetic model", ModelID: "synthetic-model",
		Provider: "openai", BaseURL: "https://upstream.example.test", APIKey: "synthetic-original-key",
		Endpoint: "/chat/completions",
	}
	status, created, apiError := requestModelJSON(t, server.Handler(), http.MethodPost, "/api/models", model)
	if status != http.StatusCreated {
		t.Fatalf("POST status=%d error=%v", status, apiError)
	}
	return db, server, model, created
}

func assertOrdinaryModelEditRoute(t *testing.T, server *Server, want *store.Model) {
	t.Helper()
	route := server.router.ResolveByID(want.ID)
	if route == nil || !reflect.DeepEqual(route.Model, want) {
		t.Fatalf("route for %q does not match the saved configuration", want.ID)
	}
}

func TestPutOrdinaryModelRequiredFields(t *testing.T) {
	for _, tc := range []struct {
		field string
		set   func(*store.Model, string)
	}{
		{"model_id", func(m *store.Model, value string) { m.ModelID = value }},
		{"base_url", func(m *store.Model, value string) { m.BaseURL = value }},
		{"api_key", func(m *store.Model, value string) { m.APIKey = value }},
		{"endpoint", func(m *store.Model, value string) { m.Endpoint = value }},
	} {
		t.Run(tc.field, func(t *testing.T) {
			db, server, model, incoming := newOrdinaryModelEditFixture(t)
			original, err := db.GetModel(model.ID)
			if err != nil {
				t.Fatal(err)
			}
			incoming.Note = "must not be saved"
			for _, blank := range []string{"", " \t "} {
				tc.set(&incoming, blank)
				status, _, apiError := requestModelJSON(t, server.Handler(), http.MethodPut, "/api/models/"+model.ID, incoming)
				if status != http.StatusBadRequest || apiError["error"] != tc.field+" 不能为空" {
					t.Errorf("PUT %s=%q: status=%d error=%v, want 400 identifying %s", tc.field, blank, status, apiError, tc.field)
				}
				after, err := db.GetModel(model.ID)
				if err != nil || !reflect.DeepEqual(after, original) {
					t.Errorf("invalid PUT did not preserve saved configuration: read error=%v", err)
				}
				assertOrdinaryModelEditRoute(t, server, original)
			}
		})
	}
}

func TestPutOrdinaryModelSavesMaskedAndReplacementKey(t *testing.T) {
	db, server, model, _ := newOrdinaryModelEditFixture(t)
	handler := server.Handler()
	path := "/api/models/" + model.ID
	status, incoming, apiError := requestModelJSON(t, handler, http.MethodGet, path, nil)
	if status != http.StatusOK || incoming.APIKey != "synt****-key" {
		t.Fatalf("GET status=%d error=%v, want masked API Key", status, apiError)
	}
	incoming.Note = "saved with original key"
	status, response, apiError := requestModelJSON(t, handler, http.MethodPut, path, incoming)
	if status != http.StatusOK || response.APIKey != incoming.APIKey {
		t.Fatalf("masked PUT status=%d error=%v", status, apiError)
	}
	saved, err := db.GetModel(model.ID)
	if err != nil || saved.APIKey != model.APIKey || saved.Note != incoming.Note {
		t.Fatalf("masked PUT did not retain the original key and save the note: read error=%v", err)
	}
	assertOrdinaryModelEditRoute(t, server, saved)

	incoming.ModelID = "replacement-model"
	incoming.BaseURL = "https://replacement.example.test"
	incoming.APIKey = "synthetic-replacement-key"
	status, _, apiError = requestModelJSON(t, handler, http.MethodPut, path, incoming)
	if status != http.StatusOK {
		t.Fatalf("replacement PUT status=%d error=%v", status, apiError)
	}
	saved, err = db.GetModel(model.ID)
	if err != nil || saved.ModelID != incoming.ModelID || saved.BaseURL != incoming.BaseURL || saved.APIKey != incoming.APIKey {
		t.Fatalf("replacement PUT did not save the new fields: read error=%v", err)
	}
	assertOrdinaryModelEditRoute(t, server, saved)
}
