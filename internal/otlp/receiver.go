package otlp

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"time"

	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	statuspb "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	_ "google.golang.org/grpc/encoding/gzip" // accept gzip-compressed gRPC requests
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/tecnosam/tailwise/internal/common"
	"github.com/tecnosam/tailwise/internal/fault"
	"github.com/tecnosam/tailwise/internal/metrics"
	"github.com/tecnosam/tailwise/internal/observe"
	"github.com/tecnosam/tailwise/internal/trace"
)

const (
	HTTPPath = "/v1/traces"

	maxRequestBytes   = 16 << 20
	contentTypeProto  = "application/x-protobuf"
	contentTypeJSON   = "application/json"
	retryAfterSeconds = "1"

	// CredentialHeader carries the ingest credential on HTTP requests, to the
	// receiver and to the JSON API; CredentialMetadata on gRPC calls.
	CredentialHeader   = "X-Tailwise-Key"
	CredentialMetadata = "x-tailwise-key"
)

// Resolver maps an ingest credential to its tenant; tenant.Provider is one.
// An error refuses the request: as UNAUTHENTICATED, or as UNAVAILABLE when it
// is worth retrying (fault.Retryable), such as a provider that cannot be
// reached.
type Resolver interface {
	Resolve(ctx context.Context, credential string) (trace.TenantID, error)
}

// unauthenticated says nothing about whether the tenant exists.
const unauthenticated = "unauthenticated"

// Sink maps a trace ID to a serialized TracesData, as Split produces.
type Sink interface {
	PublishSpans(ctx context.Context, byTrace map[string][]byte) error
}

// Receiver answers only once the sink has stored the spans, so an exporter that
// got a success can forget the batch.
type Receiver struct {
	coltracepb.UnimplementedTraceServiceServer

	sink     Sink
	tenants  Resolver
	reporter observe.Reporter
	metrics  common.RequestMetrics

	grpcServer *grpc.Server
	httpServer *http.Server
}

type ReceiverConfig struct {
	Sink Sink
	// Tenants resolves each request's credential; nil puts every span in the
	// default tenant.
	Tenants  Resolver
	Reporter observe.Reporter
	Metrics  common.RequestMetrics
}

func NewReceiver(cfg ReceiverConfig) *Receiver {
	if cfg.Reporter == nil {
		cfg.Reporter = observe.Discard
	}
	if cfg.Metrics == nil {
		cfg.Metrics = metrics.Noop{}
	}
	r := &Receiver{sink: cfg.Sink, tenants: cfg.Tenants, reporter: cfg.Reporter, metrics: cfg.Metrics}

	r.grpcServer = grpc.NewServer(grpc.MaxRecvMsgSize(maxRequestBytes), grpc.UnaryInterceptor(r.timeGRPC))
	coltracepb.RegisterTraceServiceServer(r.grpcServer, r)

	mux := http.NewServeMux()
	mux.HandleFunc("POST "+HTTPPath, r.handleHTTP)
	r.httpServer = &http.Server{
		Handler:           common.InstrumentHTTP("otlp", mux, cfg.Metrics),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	return r
}

func (r *Receiver) HTTPHandler() http.Handler { return r.httpServer.Handler }

// An empty address disables that protocol.
func (r *Receiver) Start(grpcAddr, httpAddr string) error {
	var grpcLis, httpLis net.Listener
	var err error
	if grpcAddr != "" {
		if grpcLis, err = net.Listen("tcp", grpcAddr); err != nil {
			return fmt.Errorf("otlp: gRPC listener: %w", err)
		}
	}
	if httpAddr != "" {
		if httpLis, err = net.Listen("tcp", httpAddr); err != nil {
			if grpcLis != nil {
				grpcLis.Close()
			}
			return fmt.Errorf("otlp: HTTP listener: %w", err)
		}
	}
	if grpcLis != nil {
		go func() {
			if err := r.grpcServer.Serve(grpcLis); err != nil {
				r.reporter.Report(context.Background(), fault.Unavailable(fault.OTLP, "serve gRPC", err).AsSevere())
			}
		}()
	}
	if httpLis != nil {
		go func() {
			if err := r.httpServer.Serve(httpLis); err != nil && !errors.Is(err, http.ErrServerClosed) {
				r.reporter.Report(context.Background(), fault.Unavailable(fault.OTLP, "serve HTTP", err).AsSevere())
			}
		}()
	}
	return nil
}

func (r *Receiver) Shutdown(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		r.grpcServer.GracefulStop()
		close(done)
	}()
	err := r.httpServer.Shutdown(ctx)
	select {
	case <-done:
	case <-ctx.Done():
		r.grpcServer.Stop()
		err = errors.Join(err, ctx.Err())
	}
	return err
}

func (r *Receiver) timeGRPC(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	start := time.Now()
	resp, err := handler(ctx, req)
	r.metrics.RequestFinished(ctx, metrics.Request{
		Server: "otlp", Protocol: metrics.ProtocolGRPC, Method: info.FullMethod,
		Status: int(status.Code(err)), Duration: time.Since(start),
	})
	return resp, err
}

func (r *Receiver) Export(ctx context.Context, req *coltracepb.ExportTraceServiceRequest) (*coltracepb.ExportTraceServiceResponse, error) {
	var credential string
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if vs := md.Get(CredentialMetadata); len(vs) > 0 {
			credential = vs[0]
		}
	}
	ctx, err := r.resolve(ctx, credential)
	if err != nil {
		if fault.Retryable(err) {
			return nil, status.Error(codes.Unavailable, "retry later")
		}
		return nil, status.Error(codes.Unauthenticated, unauthenticated)
	}
	if err := r.accept(ctx, req); err != nil {
		// Unavailable tells the exporter to retry with backoff.
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	return &coltracepb.ExportTraceServiceResponse{}, nil
}

func (r *Receiver) accept(ctx context.Context, req *coltracepb.ExportTraceServiceRequest) error {
	byTrace, skipped, err := Split(req.GetResourceSpans())
	if err != nil {
		return err
	}
	if skipped > 0 {
		r.reporter.Report(ctx, fault.Invalid(fault.OTLP, "accept spans",
			errors.New("spans without a valid trace or span ID were skipped")).With("spans", skipped))
	}
	if len(byTrace) == 0 {
		return nil
	}
	if err := r.sink.PublishSpans(ctx, byTrace); err != nil {
		r.reporter.Report(ctx, fault.New(fault.KindOf(err), fault.OTLP, "store spans", err).With("traces", len(byTrace)))
		return errors.New("span store unavailable, retry later")
	}
	return nil
}

// resolve puts the request's tenant on ctx, for the span store.
func (r *Receiver) resolve(ctx context.Context, credential string) (context.Context, error) {
	if r.tenants == nil {
		return ctx, nil
	}
	id, err := r.tenants.Resolve(ctx, credential)
	if err != nil {
		if fault.Retryable(err) {
			r.reporter.Report(ctx, fault.New(fault.KindOf(err), fault.OTLP, "resolve tenant, refused spans", err))
		}
		return ctx, err
	}
	return trace.WithTenant(ctx, id), nil
}

func (r *Receiver) handleHTTP(w http.ResponseWriter, req *http.Request) {
	ctx, err := r.resolve(req.Context(), req.Header.Get(CredentialHeader))
	if err != nil {
		contentType, _, _ := mime.ParseMediaType(req.Header.Get("Content-Type"))
		if contentType != contentTypeProto {
			contentType = contentTypeJSON
		}
		if fault.Retryable(err) {
			w.Header().Set("Retry-After", retryAfterSeconds)
			writeStatus(w, contentType, http.StatusServiceUnavailable, codes.Unavailable, "retry later")
			return
		}
		writeStatus(w, contentType, http.StatusUnauthorized, codes.Unauthenticated, unauthenticated)
		return
	}
	req = req.WithContext(ctx)
	export, contentType, code, err := ReadExport(w, req)
	if err != nil {
		writeStatus(w, contentType, code, codes.InvalidArgument, err.Error())
		return
	}
	if err := r.accept(req.Context(), export); err != nil {
		// 503 is one of the statuses OTLP exporters retry.
		w.Header().Set("Retry-After", retryAfterSeconds)
		writeStatus(w, contentType, http.StatusServiceUnavailable, codes.Unavailable, err.Error())
		return
	}
	writeMessage(w, contentType, http.StatusOK, &coltracepb.ExportTraceServiceResponse{})
}

// ReadExport decodes an OTLP/HTTP request body, protobuf or JSON, gzipped or
// not. On failure it returns the HTTP status to answer with, and the content
// type to write the error in.
func ReadExport(w http.ResponseWriter, req *http.Request) (export *coltracepb.ExportTraceServiceRequest, contentType string, code int, err error) {
	contentType, _, _ = mime.ParseMediaType(req.Header.Get("Content-Type"))
	if contentType != contentTypeProto && contentType != contentTypeJSON {
		// The error has to be written in some encoding; JSON is readable.
		return nil, contentTypeJSON, http.StatusUnsupportedMediaType,
			errors.New("Content-Type must be application/x-protobuf or application/json")
	}
	body, err := readBody(w, req)
	if err != nil {
		code = http.StatusBadRequest
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			code = http.StatusRequestEntityTooLarge
		}
		return nil, contentType, code, err
	}
	export = &coltracepb.ExportTraceServiceRequest{}
	if contentType == contentTypeJSON {
		err = UnmarshalJSON(body, export)
	} else {
		err = proto.Unmarshal(body, export)
	}
	if err != nil {
		return nil, contentType, http.StatusBadRequest, fmt.Errorf("invalid OTLP payload: %w", err)
	}
	return export, contentType, http.StatusOK, nil
}

func readBody(w http.ResponseWriter, req *http.Request) ([]byte, error) {
	var reader io.Reader = http.MaxBytesReader(w, req.Body, maxRequestBytes)
	switch req.Header.Get("Content-Encoding") {
	case "", "identity":
	case "gzip":
		zr, err := gzip.NewReader(reader)
		if err != nil {
			return nil, fmt.Errorf("invalid gzip body: %w", err)
		}
		defer zr.Close()
		// Bound the decompressed size too.
		reader = io.LimitReader(zr, maxRequestBytes+1)
	default:
		return nil, fmt.Errorf("unsupported Content-Encoding %q", req.Header.Get("Content-Encoding"))
	}
	body, err := io.ReadAll(reader)
	if err != nil {
		return nil, err
	}
	if len(body) > maxRequestBytes {
		return nil, &http.MaxBytesError{Limit: maxRequestBytes}
	}
	return body, nil
}

// writeStatus writes a google.rpc.Status in the request's encoding.
func writeStatus(w http.ResponseWriter, contentType string, httpCode int, code codes.Code, msg string) {
	writeMessage(w, contentType, httpCode, &statuspb.Status{Code: int32(code), Message: msg})
}

func writeMessage(w http.ResponseWriter, contentType string, httpCode int, msg proto.Message) {
	var body []byte
	if contentType == contentTypeJSON {
		body, _ = protojson.Marshal(msg)
	} else {
		body, _ = proto.Marshal(msg)
	}
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(httpCode)
	_, _ = w.Write(body)
}
