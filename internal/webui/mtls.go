package webui

// Workload mTLS. Reading needs a signed-in user or an admin token; the web
// console has no lesser role, so the same callers may change policy, and every
// change is recorded against their name.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/eghansah/orchestrator/internal/control"
	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
)

func (s *Server) handleGetMTLS(w http.ResponseWriter, r *http.Request) {
	report, err := s.ctrl.GetMTLS(r.Context(), &gen.GetMTLSRequest{Service: r.URL.Query().Get("service")})
	writeMTLS(w, report, err)
}

func (s *Server) handleSetMTLSSettings(w http.ResponseWriter, r *http.Request) {
	req := &gen.SetMTLSSettingsRequest{}
	if readProto(w, r, req) {
		report, err := s.ctrl.SetMTLSSettings(mtlsActor(r), req)
		writeMTLS(w, report, err)
	}
}

func (s *Server) handleSetMTLSPolicy(w http.ResponseWriter, r *http.Request) {
	req := &gen.SetMTLSPolicyRequest{}
	if readProto(w, r, req) {
		report, err := s.ctrl.SetMTLSPolicy(mtlsActor(r), req)
		writeMTLS(w, report, err)
	}
}

func (s *Server) handleRotateMTLSCA(w http.ResponseWriter, r *http.Request) {
	req := &gen.RotateMTLSCARequest{}
	if readProto(w, r, req) {
		report, err := s.ctrl.RotateMTLSCA(mtlsActor(r), req)
		writeMTLS(w, report, err)
	}
}

func mtlsActor(r *http.Request) context.Context {
	who, _ := r.Context().Value(callerKey{}).(caller)
	return control.WithActor(r.Context(), who.name)
}

// readProto decodes the request as protojson, which keeps an absent field
// apart from one set to false or zero.
func readProto(w http.ResponseWriter, r *http.Request, req proto.Message) bool {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<16))
	if err == nil {
		err = protojson.Unmarshal(body, req)
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return false
	}
	return true
}

func writeMTLS(w http.ResponseWriter, report *gen.MTLSReport, err error) {
	if err != nil {
		code := http.StatusInternalServerError
		switch status.Code(err) {
		case codes.InvalidArgument:
			code = http.StatusBadRequest
		case codes.NotFound:
			code = http.StatusNotFound
		case codes.FailedPrecondition:
			code = http.StatusConflict
		case codes.Unavailable:
			code = http.StatusServiceUnavailable
		}
		writeError(w, code, status.Convert(err).Message())
		return
	}
	data, err := protojson.MarshalOptions{UseProtoNames: true, EmitUnpopulated: true}.Marshal(report)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var body json.RawMessage = data
	writeJSON(w, body)
}
