package main

import (
	"bytes"
	"net/http"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestIsZenChatURLOnlyMatchesTheChatEndpoint(t *testing.T) {
	if !isZenChatURL(zenChatBase + zenChatPath) {
		t.Fatal("the chat endpoint was not recognized")
	}
	if isZenChatURL(zenChatBase + "/models") {
		t.Fatal("the models endpoint was treated as a chat request")
	}
}

func TestWriteZenRequestKeepsOpenCodeHeaderOrder(t *testing.T) {
	req := pluginapi.HTTPRequest{
		Method: "POST",
		URL:    zenChatBase + zenChatPath,
		Headers: http.Header{
			"Authorization":      {"Bearer st_test"},
			"Content-Encoding":   {"gzip"},
			"Content-Type":       {"application/json"},
			"User-Agent":         {"opencode/latest/2.6.7/desktop"},
			"X-Opencode-Client":  {"desktop"},
			"X-Opencode-Session": {"ses_d52b492abffee60TbgohcdGka4"},
			"Accept":             {"*/*"},
		},
		Body: []byte("body"),
	}
	var buf bytes.Buffer
	if err := writeZenRequest(&buf, req); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	order := []string{
		"POST " + "/inference/openai/v1/chat/completions" + " HTTP/1.1\r\n",
		"Authorization: Bearer st_test\r\n",
		"Content-Encoding: gzip\r\n",
		"Content-Type: application/json\r\n",
		"User-Agent: opencode/latest/2.6.7/desktop\r\n",
		"X-Opencode-Client: desktop\r\n",
		"X-Opencode-Session: ses_d52b492abffee60TbgohcdGka4\r\n",
		"Accept: */*\r\n",
		"Host: opencode.ai\r\n",
		"Content-Length: 4\r\n",
		"Connection: keep-alive\r\n",
	}
	at := 0
	for _, want := range order {
		i := strings.Index(out[at:], want)
		if i < 0 {
			t.Fatalf("missing or out of order %q in:\n%s", want, out)
		}
		at += i + len(want)
	}
	if !strings.HasSuffix(out, "\r\n\r\nbody") {
		t.Fatalf("body is not at the end: %q", out)
	}
}
