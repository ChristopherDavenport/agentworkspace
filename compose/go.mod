module github.com/ChristopherDavenport/agentworkspace/compose

go 1.26

// The root requirement names the version this module is released at,
// and the replace below points at the tree so the release commit can
// name a version the proxy does not serve yet. Consumers ignore the
// replace and get the require; make extracted builds the module with
// it dropped, the way a consumer does.
require github.com/ChristopherDavenport/agentworkspace v0.0.25

require go.yaml.in/yaml/v3 v3.0.6

replace github.com/ChristopherDavenport/agentworkspace => ..
