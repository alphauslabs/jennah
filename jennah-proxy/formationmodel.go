package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strconv"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// strictFormationModel refuses a formation-model write whose JSON body carries a
// field the request does not define (add-byo-formation-model, spec: "Request
// carries a secret").
//
// THE REFUSAL NEVER QUOTES THE BODY. A set request may carry a Claude API key
// (add-byo-anthropic-formation-model), and protojson's error for a malformed value
// can quote the value. So only an unknown-field error, which names the field and
// nothing it held, is passed on; every other parse failure gets a fixed message.
//
// The gateway DISCARDS unknown fields, platform-wide, so without this an access key
// or a service-account key pasted into a set request would be dropped silently and
// the request would succeed. Nothing would be stored either way, since the request
// has no field to store one in, but an administrator who sent a credential has to be
// told it was wrong to send rather than shown a success. Only these two routes: a
// strict parse everywhere would break any client that sends a field a newer server
// added.
func strictFormationModel(next http.Handler, newReq func() proto.Message) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut && r.Method != http.MethodPost {
			next.ServeHTTP(w, r)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			writeGatewayError(w, http.StatusBadRequest, codes.InvalidArgument, "Could not read the request body.")
			return
		}
		if err := (protojson.UnmarshalOptions{DiscardUnknown: false}).Unmarshal(body, newReq()); err != nil {
			writeGatewayError(w, http.StatusBadRequest, codes.InvalidArgument, strictParseRefusal(err))
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))
		next.ServeHTTP(w, r)
	})
}

// unknownFieldRe is protojson's unknown-field error, whose only quoted text is the
// field's name.
var unknownFieldRe = regexp.MustCompile(`unknown field "([A-Za-z0-9_]+)"`)

// strictParseRefusal is the message for a body that did not parse, naming an
// unknown field and otherwise quoting nothing from the body.
func strictParseRefusal(err error) string {
	const credentials = " The only credentials a formation model takes are a Claude API key in `anthropic.apiKey` or an optional bearer key in `openaiCompatible.apiKey`; " +
		"Bedrock and Vertex models take none, because the platform reaches them through an IAM role or service account."
	if m := unknownFieldRe.FindStringSubmatch(err.Error()); m != nil {
		return "The request has a field the formation model does not take: " + strconv.Quote(m[1]) + "." + credentials
	}
	return "The request body is not a valid formation model request (a value has the wrong type or the JSON is malformed)." + credentials
}

// writeGatewayError answers in the gateway's own error shape, so a client parses
// this refusal like any other.
func writeGatewayError(w http.ResponseWriter, httpStatus int, code codes.Code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(httpStatus)
	_ = json.NewEncoder(w).Encode(map[string]any{"code": int(code), "message": msg, "details": []any{}})
}

func newSetFormationModelRequest() proto.Message     { return &agentpb.SetFormationModelRequest{} }
func newPrepareFormationModelRequest() proto.Message { return &agentpb.PrepareFormationModelRequest{} }
