package identity

func addBrowserAgentPermissions(cat *permissionCatalog) {
	cat.Permissions = append(cat.Permissions,
		permission{Code: "admin.browser-agents.read", Name: "browserAgents.read", Group: "browserHome.permissionGroup", Description: "browserAgents.read"},
		permission{Code: "admin.browser-agents.manage", Name: "browserAgents.manage", Group: "browserHome.permissionGroup", Description: "browserAgents.manage"})
	cat.Dependencies["admin.browser-agents.manage"] = []string{"admin.browser-agents.read"}
}
