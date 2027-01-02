package model

import "encoding/json"

// WorkflowCapabilities mirrors only the effective action flags. Local paths
// and policy rules stay on the host and are checked again before execution.
type WorkflowCapabilities struct {
	Assess     bool `json:"patch.assess"`
	Apply      bool `json:"patch.apply"`
	Reboot     bool `json:"reboot"`
	Distribute bool `json:"file.distribute"`
}

func (a *Agent) Workflows() WorkflowCapabilities {
	var c WorkflowCapabilities
	if a == nil || !a.AgentInstalled || a.Status != AgentStatusAllowed || json.Unmarshal([]byte(a.WorkflowCapabilitiesJSON), &c) != nil {
		return WorkflowCapabilities{}
	}
	return c
}
