package content

type browserProfile struct {
	browserAgent
	Environment *browserProfileEnvironment `json:"environment,omitempty"`
}

type browserProfileCatalog struct {
	Revision int64            `json:"revision"`
	Profiles []browserProfile `json:"profiles"`
}

func (s browserAgentSettings) catalog() browserProfileCatalog {
	profiles := make([]browserProfile, 0, len(s.Profiles))
	for _, agent := range s.Profiles {
		p := browserProfile{browserAgent: agent}
		if environment, ok := s.Environments[agent.ID]; ok {
			p.Environment = &environment
		}
		profiles = append(profiles, p)
	}
	return browserProfileCatalog{s.Revision, profiles}
}

func validBrowserProfiles(profiles []browserProfile) bool {
	if profiles == nil || len(profiles) > 50 {
		return false
	}
	agents := make([]browserAgent, 0, len(profiles))
	for _, p := range profiles {
		if p.Environment != nil && !p.Environment.valid() {
			return false
		}
		agents = append(agents, p.browserAgent)
	}
	return validAgentProfiles(agents)
}

func (s *browserAgentSettings) replaceProfiles(profiles []browserProfile) {
	agents := make([]browserAgent, 0, len(profiles))
	environments := map[string]browserProfileEnvironment{}
	for _, p := range profiles {
		agents = append(agents, p.browserAgent)
		if p.Environment != nil {
			environments[p.ID] = *p.Environment
		} else if previous, exists := s.Environments[p.ID]; exists {
			// Older editors only submit UA pairs. Preserve this profile's environment.
			environments[p.ID] = previous
		}
	}
	s.Profiles, s.Environments = agents, environments
	s.Revision++
}
