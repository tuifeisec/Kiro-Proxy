// api/settings.go
// 全局设置读写接口

package api

import (
	"fmt"
	"kiro-proxy/router"
	"kiro-proxy/store"
	"maps"
	"net/http"
	"slices"
	"strings"

	json "github.com/goccy/go-json"
)

func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		settings, err := s.db.GetAllSettings()
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		delete(settings, store.AutoRoutingStageFixedBackupSetting)
		typesafeConfig, err := store.ParseTypesafeClassifierConfig(settings[store.TypesafeClassifierSetting])
		if err != nil {
			writeError(w, http.StatusInternalServerError, safeTypesafeConfigError(settings[store.TypesafeClassifierSetting], err))
			return
		}
		if typesafeConfig.APIKey != "" {
			typesafeConfig.APIKey = store.TypesafeAPIKeyMask
		}
		normalizedTypesafeConfig, err := json.Marshal(typesafeConfig)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		settings[store.TypesafeClassifierSetting] = string(normalizedTypesafeConfig)
		writeOK(w, settings)

	case http.MethodPut:
		var body map[string]string
		if err := readJSON(r, &body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
			return
		}
		if _, supplied := body[store.AutoRoutingStageFixedBackupSetting]; supplied {
			writeError(w, http.StatusBadRequest, store.AutoRoutingStageFixedBackupSetting+" is reserved for the server")
			return
		}
		rawAuto, writesAuto := body[store.AutoRoutingSetting]
		classifier, writesClassifier := body["classifier_model_id"]
		checkClassifier := writesClassifier && classifier != "" && !router.IsClassifierDisabledSetting(classifier)
		if writesAuto || writesClassifier {
			s.routingConfigMu.Lock()
			defer s.routingConfigMu.Unlock()
		}
		if checkClassifier {
			current, err := s.router.GetClassifierSetting()
			if err != nil {
				writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
			if classifier != current {
				models, err := s.db.GetModels()
				if err != nil {
					writeError(w, http.StatusInternalServerError, err.Error())
					return
				}
				disabledID := slices.ContainsFunc(models, func(model store.Model) bool {
					return model.ID == classifier && !model.Enabled
				})
				if classifier == "__typesafe__" || disabledID || router.FindClassifierModel(models, classifier) == nil {
					writeError(w, http.StatusBadRequest, fmt.Sprintf("classifier model %q is disabled or unavailable", classifier))
					return
				}
			}
		}
		if writesAuto {
			config, err := store.ParseAutoRoutingConfig(rawAuto)
			if err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
			if config.Mode != store.AutoRoutingModeDutyFixed {
				writeError(w, http.StatusBadRequest, "stage_fixed is read-only; explicitly migrate and save duty_fixed v2")
				return
			}
			models, err := s.db.GetModels()
			if err != nil {
				writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
			groups, err := s.db.GetModelGroups()
			if err != nil {
				writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
			if err := router.ValidateAutoRoutingConfig(config, models, groups); err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
			normalized, err := json.Marshal(config)
			if err != nil {
				writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
			body[store.AutoRoutingSetting] = string(normalized)
		}
		var typesafeErr error
		rawTypesafe := body[store.TypesafeClassifierSetting]
		if err := s.db.SetAPISettings(body, func(current string) (string, error) {
			normalized, err := prepareTypesafeConfigForWrite(current, rawTypesafe)
			typesafeErr = err
			return normalized, err
		}); err != nil {
			if typesafeErr != nil {
				writeError(w, http.StatusBadRequest, safeTypesafeConfigError(rawTypesafe, typesafeErr))
			} else {
				writeError(w, http.StatusInternalServerError, err.Error())
			}
			return
		}
		// 如果修改了 active_mapping_id，同步更新路由器
		if id, ok := body["active_model_id"]; ok {
			_ = id // 不再需要 active model 概念
		}
		if writesAuto {
			s.router.Reload()
		}
		writeOK(w, map[string]bool{"ok": true})

	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func prepareTypesafeConfigForWrite(storedRaw, raw string) (string, error) {
	fields := make(map[string]json.RawMessage)
	if err := json.Unmarshal([]byte(raw), &fields); err != nil {
		return "", fmt.Errorf("invalid configuration: %w", err)
	}
	if fields == nil {
		return "", fmt.Errorf("configuration must be a JSON object")
	}
	var requestedKey string
	if keyRaw, ok := fields["api_key"]; ok {
		if err := json.Unmarshal(keyRaw, &requestedKey); err != nil {
			return "", fmt.Errorf("invalid api_key: %w", err)
		}
	}
	_, writesMode := fields["enabled"]
	// The form omits enabled and the selector sends only enabled. Older clients
	// sending both mode and parameters still replace the full configuration.
	merge := !writesMode || len(fields) == 1
	if merge || requestedKey == store.TypesafeAPIKeyMask {
		storedConfig, err := store.ParseTypesafeClassifierConfig(storedRaw)
		if err != nil {
			return "", fmt.Errorf("%s", safeTypesafeConfigError(storedRaw, err))
		}
		if requestedKey == store.TypesafeAPIKeyMask {
			if storedConfig.APIKey == "" {
				return "", fmt.Errorf("api_key masked placeholder cannot be used when no API key is stored")
			}
			restoredKey, err := json.Marshal(storedConfig.APIKey)
			if err != nil {
				return "", err
			}
			fields["api_key"] = restoredKey
		}
		if merge {
			storedJSON, err := json.Marshal(storedConfig)
			if err != nil {
				return "", err
			}
			var merged map[string]json.RawMessage
			if err := json.Unmarshal(storedJSON, &merged); err != nil {
				return "", err
			}
			maps.Copy(merged, fields)
			fields = merged
		}
	}
	requestConfig, err := json.Marshal(fields)
	if err != nil {
		return "", err
	}
	config, err := store.ParseTypesafeClassifierConfig(string(requestConfig))
	if err != nil {
		return "", fmt.Errorf("%s", safeTypesafeConfigError(string(requestConfig), err))
	}
	normalized, err := json.Marshal(config)
	if err != nil {
		return "", err
	}
	return string(normalized), nil
}

func safeTypesafeConfigError(raw string, err error) string {
	message := err.Error()
	fields := make(map[string]json.RawMessage)
	if json.Unmarshal([]byte(raw), &fields) == nil {
		for _, field := range []string{"api_key", "base_url", "proxy_url"} {
			var value string
			if json.Unmarshal(fields[field], &value) != nil || value == "" {
				continue
			}
			message = strings.ReplaceAll(message, value, "[redacted]")
			trimmed := strings.TrimSpace(value)
			if trimmed != value {
				message = strings.ReplaceAll(message, trimmed, "[redacted]")
			}
			if field == "proxy_url" && !strings.Contains(trimmed, "://") {
				message = strings.ReplaceAll(message, "http://"+trimmed, "[redacted]")
			}
		}
	}
	return message
}

func (s *Server) handleReload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	s.reloadRoutingConfig()
	writeOK(w, map[string]bool{"ok": true})
}
