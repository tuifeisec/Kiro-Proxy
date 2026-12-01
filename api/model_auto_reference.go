package api

import (
	"fmt"
	"net/http"
	"slices"

	"kiro-proxy/router"
	"kiro-proxy/store"
)

func (s *Server) reloadRoutingConfig() {
	s.routingConfigMu.Lock()
	defer s.routingConfigMu.Unlock()
	s.router.Reload()
}

// checkAutoModelMutation runs under routingConfigMu. A nil replacement deletes the model.
func (s *Server) checkAutoModelMutation(w http.ResponseWriter, id string, replacement *store.Model) bool {
	raw, err := s.db.GetSetting(store.AutoRoutingSetting)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return false
	}
	config, err := store.ParseAutoRoutingConfig(raw)
	if err != nil || !config.Enabled {
		// A model edit cannot fix the stored format. Reload still reports its parse error.
		return true
	}
	before, err := s.db.GetModels()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return false
	}
	index := slices.IndexFunc(before, func(model store.Model) bool { return model.ID == id })
	if index < 0 {
		return true
	}
	after := slices.Clone(before)
	if replacement == nil {
		after = slices.Delete(after, index, index+1)
	} else {
		after[index] = *replacement
	}
	groups, err := s.db.GetModelGroups()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return false
	}
	if err := invalidatedAutoReference(config, before, after, groups); err != nil {
		writeError(w, http.StatusConflict, "模型变更会使已启用的 Auto 配置失效: "+err.Error())
		return false
	}
	return true
}

func invalidatedAutoReference(config store.AutoRoutingConfig, before, after []store.Model, groups []store.ModelGroup) error {
	err := router.ValidateAutoRoutingConfig(config, after, groups)
	if err == nil || router.ValidateAutoRoutingConfig(config, before, groups) == nil {
		return err
	}

	// Existing invalid references must not mask failures of other targets or block their repair.
	probe := store.AutoRoutingConfig{Version: config.Version, Mode: config.Mode, Layout: config.Layout}
	check := func() error {
		if err := router.ValidateAutoRoutingConfig(probe, before, groups); err != nil {
			return nil
		}
		return router.ValidateAutoRoutingConfig(probe, after, groups)
	}
	probe.DefaultModelID = config.DefaultModelID
	if err := check(); err != nil {
		return err
	}
	probe.DefaultModelID = ""

	if config.Mode == store.AutoRoutingModeStageFixed {
		for i, stage := range []*string{&probe.StageModels.Run, &probe.StageModels.Plan, &probe.StageModels.Implement, &probe.StageModels.Review, &probe.StageModels.Finalize} {
			*stage = config.StageModels.ModelIDs()[i]
			if err := check(); err != nil {
				return err
			}
			*stage = ""
		}
		return nil
	}
	for _, duty := range store.AutoDutyNames(config.Layout) {
		if target, ok := config.DutyModels[duty]; ok {
			probe.DutyModels = map[string]store.AutoDutyTarget{duty: target}
			if err := check(); err != nil {
				return err
			}
		}
	}
	probe.DutyModels = nil
	for i := range config.NodeOverrides {
		probe.NodeOverrides = config.NodeOverrides[i : i+1]
		if err := check(); err != nil {
			return fmt.Errorf("节点覆盖规则 #%d: %w", i+1, err)
		}
	}
	return nil
}
