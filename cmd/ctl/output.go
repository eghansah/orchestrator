package main

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// Exit codes are part of the interface for scripts and agents; do not renumber.
const (
	exitError     = 1 // anything not covered below
	exitUsage     = 2 // bad flags or arguments
	exitAuth      = 3 // token missing, wrong or not allowed to do this
	exitNotFound  = 4
	exitRejected  = 5 // the cluster refused the request; changing it may help
	exitRetryable = 6 // no leader, unreachable or timed out; the same request may work later
	exitFailed    = 7 // accepted, but the workload failed
	exitWaiting   = 8 // accepted, and still not running when --timeout ran out
)

// jsonOutput is set by --json. Results go to stdout and errors to stderr, both
// as JSON.
var jsonOutput bool

var jsonOptions = protojson.MarshalOptions{UseProtoNames: true, EmitUnpopulated: true}

// emit prints msg and returns true when JSON output was asked for, so callers
// can skip their table.
func emit(msg proto.Message) bool {
	if !jsonOutput {
		return false
	}
	fmt.Println(string(marshalJSON(msg)))
	return true
}

func marshalJSON(msg proto.Message) []byte {
	raw, err := jsonOptions.Marshal(msg)
	if err != nil {
		die("encode output: %v", err)
	}
	// protojson varies its spacing on purpose; normalise it.
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		die("encode output: %v", err)
	}
	out, err := json.Marshal(v)
	if err != nil {
		die("encode output: %v", err)
	}
	return out
}

// report prints the outcome of a change: msg as JSON when that was asked for
// (or {"ok":true} when the call returns nothing), otherwise the given sentence.
func report(msg proto.Message, format string, args ...any) {
	switch {
	case !jsonOutput:
		fmt.Printf(format, args...)
	case msg == nil:
		fmt.Println(`{"ok":true}`)
	default:
		fmt.Println(string(marshalJSON(msg)))
	}
}

// stripJSONFlag accepts --json after the command as well as before it. It is
// not looked for where the arguments may include a container's own command.
func stripJSONFlag(cmd string, args []string) []string {
	if cmd == "run" || cmd == "cron" {
		return args
	}
	own := args
	if end := slices.Index(args, "--"); cmd == "exec" && end >= 0 {
		own = args[:end] // the rest belongs to the command being run
	}
	if i := slices.Index(own, "--json"); i >= 0 {
		jsonOutput = true
		return slices.Delete(slices.Clone(args), i, i+1)
	}
	return args
}

// exitCodeFor classifies an error returned by the server.
func exitCodeFor(err error) int {
	st, ok := status.FromError(err)
	if !ok {
		return exitError
	}
	switch st.Code() {
	case codes.Unauthenticated, codes.PermissionDenied:
		return exitAuth
	case codes.NotFound:
		return exitNotFound
	case codes.Unavailable, codes.DeadlineExceeded, codes.ResourceExhausted, codes.Aborted:
		return exitRetryable
	case codes.FailedPrecondition:
		if strings.Contains(st.Message(), "not the leader") {
			return exitRetryable
		}
		return exitRejected
	case codes.InvalidArgument, codes.AlreadyExists, codes.OutOfRange:
		return exitRejected
	default:
		return exitError
	}
}

var exitNames = map[int]string{
	exitError: "error", exitUsage: "usage", exitAuth: "auth", exitNotFound: "not_found",
	exitRejected: "rejected", exitRetryable: "retryable", exitFailed: "failed", exitWaiting: "timeout",
}

func fail(code int, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	if jsonOutput {
		fmt.Fprintln(os.Stderr, string(errorJSON(code, msg, failDetails)))
	} else {
		fmt.Fprintln(os.Stderr, "error: "+msg)
	}
	os.Exit(code)
}

// failDetails are extra fields for the error object in --json output, such as
// rolled_back for a failed stack update. Set before calling fail.
var failDetails map[string]any

// errorJSON is the --json form of an error.
func errorJSON(code int, msg string, details map[string]any) []byte {
	obj := map[string]any{"code": exitNames[code], "message": msg}
	for k, v := range details {
		obj[k] = v
	}
	out, _ := json.Marshal(map[string]any{"error": obj})
	return out
}

// die exits with the code that fits the first error among args.
func die(format string, args ...any) {
	code := exitError
	for _, a := range args {
		if err, ok := a.(error); ok {
			code = exitCodeFor(err)
			break
		}
	}
	fail(code, format, args...)
}
