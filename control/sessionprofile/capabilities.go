package sessionprofile

// Focused capabilities let an application negotiate functionality without
// destructive Session creation probes. They do not grant execution authority.
const (
	CapabilityModelCapabilities         = "session-model-capabilities-v1"
	CapabilityHotConfiguration          = "session-hot-configuration-v1"
	CapabilityNativeExecution           = "session-native-execution-v1"
	CapabilityWorkspaceBinding          = "session-workspace-binding-v1"
	CapabilityBackgroundActivation      = "session-background-activation-v1"
	CapabilityResourceTransfer          = "session-resource-transfer-v1"
	CapabilityMediaResources            = "session-media-resources-v1"
	CapabilityNativePlugins             = "session-native-plugins-v1"
	CapabilityNativePluginConfiguration = "native-session-plugin-configuration-v1"
	CapabilityAtomicCapabilities        = "session-atomic-capabilities-v1"
	CapabilityMCPSourceConsent          = "session-mcp-source-consent-v1"
	CapabilityToolSets                  = "session-profile-tool-sets-v1"
	CapabilityComputerUseToolSet        = "session-profile-computer-use-v1"
)
