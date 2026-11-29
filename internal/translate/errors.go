// Package translate converts OpenAI Chat Completions payloads to the internal
// Cloud Code request and back, including the streaming chunk rules. It does
// pure request/response translation: no transport, no envelope dispatch.
package translate

import "net/http"

// Kind separates local, client-caused rejections from the streaming-correctness
// rule that a stream without a parsed upstream finishReason must never be
// closed with a finish chunk or [DONE].
type Kind int

const (
	// KindClientError is a request the client must fix (malformed JSON, images,
	// unsupported roles, unknown tool-call ids). Maps to HTTP 400.
	KindClientError Kind = iota + 1
	// KindDeadStream reports an upstream stream that ended without a parsed
	// finishReason. Translate works for non-streaming, but the streaming handler
	// must compare the returned status against StatusCompleted and abort the
	// connection instead of sending a finish chunk or [DONE].
	KindDeadStream
)

// Error is a typed translation failure that never embeds request content.
type Error struct {
	Kind    Kind
	Message string
}

func (e *Error) Error() string { return "translate: " + e.Message }

// StatusCode is the HTTP status the gateway should answer with. A dead stream
// has no normal answer, so it maps to 502 and callers must abort instead.
func (e *Error) StatusCode() int {
	if e.Kind == KindClientError {
		return http.StatusBadRequest
	}
	return http.StatusBadGateway
}

func clientError(message string) *Error { return &Error{Kind: KindClientError, Message: message} }

// ClientError exposes a 400 client rejection to callers that reject a request
// before translation, such as an unsupported reasoning_effort.
func ClientError(message string) *Error { return clientError(message) }

const (
	msgUnsupportedImage   = "konten gambar/multimodal belum didukung; fase pertama hanya teks"
	msgUnsupportedContent = "tipe konten tidak didukung; fase pertama hanya teks"
	msgUnsupportedRole    = "peran pesan tidak didukung"
	msgUnsupportedPart    = "bagian pesan tidak didukung"
	msgEmptyMessages      = "messages kosong"
	msgUnknownToolCallID  = "tool_call_id tidak dikenal; nama tool tidak dapat ditentukan"
	msgBadToolCallID      = "id tool_calls harus bertipe string"
	msgBadMaxTokens       = "max_tokens harus berupa bilangan bulat"
	msgBadTemperature     = "temperature harus berupa angka"
	msgBadTopP            = "top_p harus berupa angka"
	msgBadTopK            = "top_k harus berupa bilangan bulat"
	msgBadStream          = "stream harus berupa boolean"
	msgBadTools           = "tools harus berupa larik objek berisi function"
	msgBadToolFunction    = "definisi function tool tidak valid"
	msgBadFunctionName    = "nama function kosong"
	msgBadFunctionArgs    = "arguments pada tool_calls harus berupa string JSON"
	msgInvalidJSON        = "body bukan JSON valid"
)
