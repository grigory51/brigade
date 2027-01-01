package main

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"time"
)

func main() {
	in := json.NewDecoder(os.Stdin)
	out := json.NewEncoder(os.Stdout)
	var prompted bool
	for {
		var req struct {
			ID     json.RawMessage
			Method string
			Params struct {
				Prompt []struct{ Text string }
			}
		}
		if err := in.Decode(&req); err == io.EOF {
			return
		} else if err != nil {
			log.Fatal(err)
		}
		if req.ID == nil {
			continue
		}
		var result any
		switch req.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": 1, "agentCapabilities": struct{}{}}
		case "session/new":
			result = map[string]string{"sessionId": "bench"}
		case "session/prompt":
			if prompted || len(req.Params.Prompt) != 1 {
				log.Fatal("expected one prompt per adapter process")
			}
			prompted = true
			text := req.Params.Prompt[0].Text
			if text == "left" || text == "right" {
				waitForPeer(text)
			}
			update := map[string]any{
				"sessionUpdate": "agent_message_chunk",
				"content":       map[string]string{"type": "text", "text": "reply:" + text},
			}
			if err := out.Encode(map[string]any{
				"jsonrpc": "2.0", "method": "session/update",
				"params": map[string]any{"sessionId": "bench", "update": update},
			}); err != nil {
				log.Fatal(err)
			}
			result = map[string]string{"stopReason": "end_turn"}
		default:
			log.Fatalf("unexpected method: %s", req.Method)
		}
		if err := out.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result}); err != nil {
			log.Fatal(err)
		}
	}
}

// Оба процесса должны войти в session/prompt до первого ответа.
func waitForPeer(text string) {
	for _, dir := range []string{".", os.Getenv("HOME")} {
		if err := os.Mkdir(dir+"/isolation", 0o700); err != nil {
			log.Fatal(err)
		}
	}
	peer := map[string]string{"left": "right", "right": "left"}[text]
	if err := os.Mkdir("/tmp/"+text, 0o700); err != nil {
		log.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, err := os.Stat("/tmp/" + peer)
		if err == nil {
			return
		}
		if !errors.Is(err, os.ErrNotExist) || time.Now().After(deadline) {
			log.Fatalf("waiting for concurrent prompt: %v", err)
		}
		time.Sleep(time.Millisecond)
	}
}
