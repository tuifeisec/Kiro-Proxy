package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"kiro-proxy/store"
)

func TestTypesafeParameterSavePreservesLatestClassifierMode(t *testing.T) {
	for _, tc := range []struct {
		name        string
		initial     string
		mode        string
		params      string
		legacyModel string
		enabled     bool
	}{
		{
			name:        "Typesafe to disabled",
			initial:     `{"enabled":true,"api_key":"old-key","model":"before"}`,
			mode:        `{"enabled":false}`,
			params:      `{"api_key":"****","model":"after"}`,
			legacyModel: "__disabled__",
		},
		{
			name:        "disabled to Typesafe",
			initial:     `{"enabled":false,"api_key":"old-key","model":"before"}`,
			mode:        `{"enabled":true}`,
			params:      `{"model":"after"}`,
			legacyModel: "__disabled__",
			enabled:     true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, server := newTypesafeSettingsTestServer(t)
			if err := db.SetSetting(store.TypesafeClassifierSetting, tc.initial); err != nil {
				t.Fatal(err)
			}
			status, settings, body := getTypesafeSettings(t, server)
			var opened store.TypesafeClassifierConfig
			if status != http.StatusOK || json.Unmarshal([]byte(settings[store.TypesafeClassifierSetting]), &opened) != nil || opened.Enabled == tc.enabled || opened.APIKey != "****" {
				t.Fatalf("opened form: status=%d body=%s", status, body)
			}

			// Another client rotates the key and saves the opposite selection.
			if status := putTypesafeSettings(t, server, `{"api_key":"current-key"}`, nil); status != http.StatusOK {
				t.Fatalf("rotate key: status=%d", status)
			}
			if status := putTypesafeSettings(t, server, tc.mode, map[string]string{"classifier_model_id": tc.legacyModel}); status != http.StatusOK {
				t.Fatalf("save classifier mode: status=%d", status)
			}
			if status := putTypesafeSettings(t, server, tc.params, nil); status != http.StatusOK {
				t.Fatalf("save parameters from open form: status=%d", status)
			}

			assertTypesafeSettings(t, db, tc.enabled, "after", "current-key", tc.legacyModel)
		})
	}
}

func TestTypesafeParameterAndModeWritesCanOverlap(t *testing.T) {
	db, server := newTypesafeSettingsTestServer(t)
	if err := db.SetSetting(store.TypesafeClassifierSetting, `{"enabled":true,"api_key":"before-key","model":"before"}`); err != nil {
		t.Fatal(err)
	}
	parameters := make(chan int, 1)
	selection := make(chan int, 1)
	start := make(chan struct{})
	go func() {
		<-start
		parameters <- putTypesafeSettings(t, server, `{"api_key":"after-key","model":"after"}`, nil)
	}()
	go func() {
		<-start
		selection <- putTypesafeSettings(t, server, `{"enabled":false}`, map[string]string{"classifier_model_id": "__disabled__"})
	}()
	close(start)
	if paramStatus, selectionStatus := <-parameters, <-selection; paramStatus != http.StatusOK || selectionStatus != http.StatusOK {
		t.Fatalf("concurrent save statuses: parameters=%d selection=%d", paramStatus, selectionStatus)
	}
	assertTypesafeSettings(t, db, false, "after", "after-key", "__disabled__")
}

func assertTypesafeSettings(t *testing.T, db *store.DB, wantEnabled bool, wantModel, wantKey, wantLegacyModel string) {
	t.Helper()
	settings, err := db.GetAllSettings()
	if err != nil {
		t.Fatal(err)
	}
	config, err := store.ParseTypesafeClassifierConfig(settings[store.TypesafeClassifierSetting])
	if err != nil || config.Enabled != wantEnabled || config.Model != wantModel || config.APIKey != wantKey || settings["classifier_model_id"] != wantLegacyModel {
		t.Fatalf("stored config=%#v legacy=%q error=%v", config, settings["classifier_model_id"], err)
	}
}

func TestClassifierSelectionPutDisablesTypesafeAndPreservesConfig(t *testing.T) {
	db, server := newTypesafeSettingsTestServer(t)
	initialConfig := `{"enabled":true,"base_url":"https://typesafe.example/v1","api_key":"existing-key","model":"custom-model","timeout_seconds":30,"input_price_per_million":0.5,"proxy_url":"http://127.0.0.1:7890"}`
	if err := db.SetSetting(store.TypesafeClassifierSetting, initialConfig); err != nil {
		t.Fatal(err)
	}
	if err := db.SetSetting("classifier_model_id", "legacy-model"); err != nil {
		t.Fatal(err)
	}
	if err := db.SetSetting("unrelated_setting", "keep me"); err != nil {
		t.Fatal(err)
	}

	configWithMask := `{"enabled":false,"base_url":"https://typesafe.example/v1","api_key":"****","model":"custom-model","timeout_seconds":30,"input_price_per_million":0.5,"proxy_url":"http://127.0.0.1:7890"}`
	status := putTypesafeSettings(t, server, configWithMask, map[string]string{
		"classifier_model_id": "ordinary-model",
	})
	if status != http.StatusOK {
		t.Fatalf("selection PUT status=%d", status)
	}

	storedRaw, err := db.GetSetting(store.TypesafeClassifierSetting)
	if err != nil {
		t.Fatal(err)
	}
	config, err := store.ParseTypesafeClassifierConfig(storedRaw)
	if err != nil {
		t.Fatalf("parse stored Typesafe config: %v", err)
	}
	if config.Enabled || config.APIKey != "existing-key" || config.BaseURL != "https://typesafe.example/v1" || config.Model != "custom-model" || config.TimeoutSeconds != 30 || config.InputPricePerMillion != 0.5 || config.ProxyURL != "http://127.0.0.1:7890" {
		t.Fatalf("stored Typesafe config = %#v", config)
	}
	for key, want := range map[string]string{
		"classifier_model_id": "ordinary-model",
		"unrelated_setting":   "keep me",
	} {
		got, err := db.GetSetting(key)
		if err != nil || got != want {
			t.Errorf("GetSetting(%q) = %q, error=%v; want %q", key, got, err, want)
		}
	}
}

func TestClassifierSelectionCannotEnableTypesafeWithoutKey(t *testing.T) {
	db, server := newTypesafeSettingsTestServer(t)
	if err := db.SetSetting("classifier_model_id", "legacy-model"); err != nil {
		t.Fatal(err)
	}
	if err := db.SetSetting("unrelated_setting", "before"); err != nil {
		t.Fatal(err)
	}

	status := putTypesafeSettings(t, server, `{"enabled":true,"api_key":""}`, map[string]string{
		"classifier_model_id": "must-not-save",
		"unrelated_setting":   "after",
	})
	if status != http.StatusBadRequest {
		t.Fatalf("selection PUT status=%d, want %d", status, http.StatusBadRequest)
	}
	for key, want := range map[string]string{
		"classifier_model_id": "legacy-model",
		"unrelated_setting":   "before",
	} {
		got, err := db.GetSetting(key)
		if err != nil || got != want {
			t.Errorf("GetSetting(%q) = %q, error=%v; want %q", key, got, err, want)
		}
	}
	configRaw, err := db.GetSetting(store.TypesafeClassifierSetting)
	if err != nil || configRaw != "" {
		t.Errorf("Typesafe config = %q, error=%v; want no stored config", configRaw, err)
	}
}
