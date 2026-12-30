# Attempt-scoped delegation transport

The local broker exposes callbacks from one active Runtime Attempt. The SDK
owns transport and the Core owns authorization and scheduling. The broker
keeps request keys and MCP framing in memory until the attempt ends.

The original `delegate_agent`, `get_delegated_run` and `wait_delegated_run`
remain available for configured targets. Single creations stay serial.
A negotiated parent can add `delegate_batch`, `get_delegated_batch` and
`wait_delegated_batch`. A group reserves a local key plus one key for each of
two to four ordered children. The shared limit is 64. Only the first exact
request can create that group. The same key and original input can advance
unstarted slots while the parent is live. Every replay rereads authorized
state. Local keys and cursors confer no authority.

A bounded number of requests can run concurrently on each socket. Responses
are keyed by JSON-RPC ID and may arrive out of order. No network wait,
question, approval or creation callback runs under the request-map mutex.
The Worker keeps responsibility for cancellation, reconnects and pending
parent results.

Same-UID CLI and Agent Node installations retain private temporary directories
and sockets (0700/0600). Official Provider containers use
`OPENLINKER_AGENT_DELEGATION_BROKER_ROOT=/delegation-tool`, an isolated tmpfs
owned by Runtime UID 10001 and Provider GID 10002 with mode 2710. The broker
validates that explicit group boundary, then creates per-Attempt 0710 directories
and 0660 sockets. The Provider can connect to its supplied socket path but cannot
list or modify the broker root, read Runtime credentials, or choose a Core URL.
Unrelated UIDs have no access. The supplied Compose profiles mount this tmpfs
and leave delegation disabled until `OPENLINKER_AGENT_DELEGATION_TARGETS` is set.

CI runs a Linux test as root that starts the broker as UID 10001, completes the
MCP delegation/result exchange as UID 10002, and rejects UID 10003. SDK tests
separately exercise negotiated reads through Worker transport/policy wrappers,
Attempt cancellation, and request proofs. Real Provider/Core acceptance is
still required to verify the complete model-to-child-to-parent flow.
