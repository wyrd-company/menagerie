package agentsession

import "time"

// Request waits for host checks. The agent allows a short grace after the
// controller's wait so a caller that leaves cannot leave a check running.
const (
	CredentialSelectionWait = 2 * time.Second
	TemplateCheckWait       = 2 * time.Minute
	BackupWriteWait         = time.Minute
	// Leave time to check credential fit before the write check starts.
	BackupCheckWait = BackupWriteWait + 20*time.Second
	AgentCheckGrace = 5 * time.Second
)
