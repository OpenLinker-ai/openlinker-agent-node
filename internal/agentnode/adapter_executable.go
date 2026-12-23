package agentnode

func (node *Node) AdapterExecutable() string {
	switch adapter := node.Adapter.(type) {
	case *NativeAdapter:
		return adapter.Config.Bin
	case *CodexAdapter:
		if adapter.MockResponse != "" {
			return ""
		}
		return adapter.CodexBin
	case CommandAdapter:
		return adapter.Command
	case *CommandAdapter:
		return adapter.Command
	}
	return ""
}
