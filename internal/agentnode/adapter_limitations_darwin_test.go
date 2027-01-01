package agentnode

import (
	"context"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/sessionsandbox"
)

const codexThatSharesPrograms = `#!/bin/sh
case "$*" in
--version) echo 'codex-cli 0.156.0'; exit ;;
'app-server --help') echo 'app-server generate-json-schema --listen --config --disable'; exit ;;
*' sandbox '*) while [ "$1" != -- ]; do shift; done; shift ;;
*) exit 99 ;;
esac
workspace=$(pwd -P); home=$(cd ../home && pwd -P); temp=$(cd "$TMPDIR" && pwd -P)
exec /usr/bin/env -i PATH=/usr/bin:/bin:/usr/sbin:/sbin HOME="$home" TMPDIR="$temp" /usr/bin/sandbox-exec -p "(version 1)(deny default)(allow process-info* process-exec process-fork sysctl-read file-read-metadata)(allow file-read* (literal \"/\") (subpath \"/bin\") (subpath \"/usr\") (subpath \"/System\") (subpath \"/private/var/select\") (literal \"/dev/null\"))(allow file-write-data (literal \"/dev/null\"))(allow file-read* file-write* (subpath \"$workspace\") (subpath \"$home\") (subpath \"$temp\"))" "$@"
`

func withoutFirstRunDelay(t *testing.T, program string) string {
	t.Helper()
	if err := exec.Command(program).Run(); err != nil {
		t.Fatal(err)
	}
	return program
}

func TestStartupCheckTellsTheNodeWhatCodexCannotHide(t *testing.T) {
	directory := t.TempDir()
	adapter := &CodexAdapter{
		CodexBin:           writeFakeCodex(t, codexThatSharesPrograms),
		DelegationProxyBin: withoutFirstRunDelay(t, writeFakeCodex(t, "#!/bin/sh\necho '{\"protocol\":\"openlinker.agent-host.v1\",\"delegation_proxy\":true}'\n")),
		SessionIsolation:   sessionsandbox.Config{Mode: "native", Root: filepath.Join(directory, "sessions"), Namespace: "limitations"},
		SessionReuse:       true, Env: []string{"HOME=" + t.TempDir(), "PATH=/usr/bin:/bin:/usr/sbin:/sbin"},
	}
	if limitations := adapter.IsolationLimitations(); len(limitations) != 0 {
		t.Fatalf("limitations before the check = %v", limitations)
	}
	if err := adapter.Preflight(context.Background()); err != nil {
		t.Fatal(err)
	}
	if limitations := adapter.IsolationLimitations(); !slices.Contains(limitations, "a command can read the start arguments and environment of other programs of this account") {
		t.Fatalf("limitations = %v", limitations)
	}
}
