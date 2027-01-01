package agentnode

import "strings"

func (node *Node) AdapterExecutable() (setting, executable string) {
	switch adapter := node.Adapter.(type) {
	case *NativeAdapter:
		setting, executable = "OPENLINKER_AGENT_NODE_"+strings.ToUpper(adapter.Config.Provider)+"_BIN", adapter.Config.Bin
		if executable == "" && adapter.Config.ACPAgent != nil {
			executable = adapter.Config.ACPAgent.Command
		}
	case *CodexAdapter:
		if adapter.MockResponse == "" {
			setting, executable = "OPENLINKER_AGENT_NODE_CODEX_BIN", adapter.CodexBin
		}
	case CommandAdapter:
		setting, executable = "OPENLINKER_AGENT_NODE_COMMAND", adapter.Command
	case *CommandAdapter:
		setting, executable = "OPENLINKER_AGENT_NODE_COMMAND", adapter.Command
	}
	if executable == "" {
		return "", ""
	}
	return setting, executable
}
