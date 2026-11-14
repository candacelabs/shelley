package claudetool

import "context"

// Sandbox runs a conversation's commands somewhere other than this host's
// shell (csf: a sandbox per conversation). A nil Sandbox runs them here.
type Sandbox interface {
	// WorkingDir is the directory the conversation's tools work in: the bash
	// tool's start, and where the file tools read and write. It is a path in
	// the sandbox (e.g. /src), not necessarily one on this host.
	WorkingDir(ctx context.Context, conversationID string) (string, error)
	// Wrap is the shell command that runs command, in wd (a sandbox path under
	// WorkingDir), inside the conversation's sandbox. The bash tool's job
	// wrapper still runs on this host, so output and exit status flow back.
	Wrap(conversationID string, command string, wd string) string
	// Files is the conversation's files, which the file tools read and write
	// in place of this host's. It confines them to the sandbox.
	Files(ctx context.Context, conversationID string) (FileBackend, error)
}
