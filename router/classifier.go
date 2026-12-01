package router

import "kiro-proxy/store"

const ClassifierDisabledSetting = "__disabled__"

func IsClassifierDisabledSetting(value string) bool {
	return value == ClassifierDisabledSetting
}

// FindClassifierModel matches enabled models by internal ID, display name, then upstream ModelID.
func FindClassifierModel(models []store.Model, reference string) *store.Model {
	var nameMatch, modelIDMatch *store.Model
	for i := range models {
		m := &models[i]
		if !m.Enabled {
			continue
		}
		if m.ID == reference {
			return m
		}

		name := m.Name
		if name == "" {
			name = m.ModelID
		}
		if nameMatch == nil && name == reference {
			nameMatch = m
		}
		if modelIDMatch == nil && m.ModelID == reference {
			modelIDMatch = m
		}
	}
	if nameMatch != nil {
		return nameMatch
	}
	return modelIDMatch
}
