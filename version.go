package traefikllmgateway

// devPluginVersion marks an unstamped build; telemetry stays off while
// pluginVersion equals it.
const devPluginVersion = "0.0.0-dev"

// pluginVersion is stamped by ./workflow-prepare.sh before a release; Yaegi
// cannot read it from build info. It backs GET /admin/api/overview and
// telemetry. The script rewrites this line by name, and the literal must equal
// devPluginVersion's.
const pluginVersion = "0.0.0-dev"
