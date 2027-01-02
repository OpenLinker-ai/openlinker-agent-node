package readonly

import (
	"encoding/json"
	"fmt"
	"net/http"
)

func streamNativeText(w http.ResponseWriter, provider, model, text string) error {
	w.Header().Set("Content-Type", "text/event-stream")
	var failed error
	emit := func(kind string, fields nativeObject) {
		if failed != nil {
			return
		}
		fields["type"] = kind
		value, err := json.Marshal(fields)
		if err != nil {
			failed = err
			return
		}
		prefix := ""
		if provider == "claude" {
			prefix = "event: " + kind + "\n"
		}
		_, failed = fmt.Fprintf(w, "%sdata: %s\n\n", prefix, value)
	}
	if provider == "codex" {
		item := nativeObject{"id": "msg_native", "type": "message", "role": "assistant", "phase": "final_answer", "status": "completed", "content": []any{nativeObject{"type": "output_text", "text": text, "annotations": []any{}}}}
		emit("response.created", nativeObject{"response": nativeObject{"id": "resp_native"}})
		emit("response.output_item.done", nativeObject{"output_index": 0, "item": item})
		emit("response.completed", nativeObject{"response": nativeObject{"id": "resp_native", "status": "completed", "output": []any{item}}})
	} else {
		emit("message_start", nativeObject{"message": nativeObject{"id": "msg_native", "type": "message", "role": "assistant", "model": model, "content": []any{}, "usage": nativeObject{"input_tokens": 0, "output_tokens": 0}}})
		emit("content_block_start", nativeObject{"index": 0, "content_block": nativeObject{"type": "text", "text": ""}})
		emit("content_block_delta", nativeObject{"index": 0, "delta": nativeObject{"type": "text_delta", "text": text}})
		emit("content_block_stop", nativeObject{"index": 0})
		emit("message_delta", nativeObject{"delta": nativeObject{"stop_reason": "end_turn", "stop_sequence": nil}, "usage": nativeObject{"output_tokens": 0}})
		emit("message_stop", nativeObject{})
	}
	return failed
}
