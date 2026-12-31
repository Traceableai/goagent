package opentelemetry // import "github.com/Traceableai/goagent/hypertrace/goagent/instrumentation/opentelemetry"

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	modbsp "github.com/Traceableai/goagent/hypertrace/goagent/instrumentation/opentelemetry/batchspanprocessor"
	"github.com/Traceableai/goagent/hypertrace/goagent/instrumentation/opentelemetry/errorhandler"
	"github.com/Traceableai/goagent/hypertrace/goagent/instrumentation/opentelemetry/identifier"
	"github.com/Traceableai/goagent/hypertrace/goagent/instrumentation/opentelemetry/internal/metrics"
	otelzap "github.com/Traceableai/goagent/hypertrace/goagent/instrumentation/opentelemetry/logs/zap"
	"github.com/Traceableai/goagent/hypertrace/goagent/sdk"
	sdkconfig "github.com/Traceableai/goagent/hypertrace/goagent/sdk/config"
	"github.com/Traceableai/goagent/hypertrace/goagent/version"
	"github.com/go-logr/zapr"
	config "github.com/hypertrace/agent-config/gen/go/v1"
	"go.opentelemetry.io/contrib/propagators/b3"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetricgrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace"
	otlpgrpc "go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	otlphttp "go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/exporters/stdout/stdoutmetric"
	"go.opentelemetry.io/otel/exporters/stdout/stdouttrace"
	"go.opentelemetry.io/otel/exporters/zipkin"
	"go.opentelemetry.io/otel/log/global"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.4.0"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/resolver"
)

const (
	gzipStr                  = "gzip"
	tracaebleaiAgentTokenKey = "traceableai-agent-token"
)

var (
	batchTimeout          = time.Duration(200) * time.Millisecond
	traceProviders        map[string]*sdktrace.TracerProvider
	globalSampler         sdktrace.Sampler
	initialized           = false
	enabled               = false
	mu                    sync.Mutex
	exporterFactory       func(opts ...ServiceOption) (sdktrace.SpanExporter, error)
	configFactory         func() *config.AgentConfig
	versionInfoAttributes = []attribute.KeyValue{
		semconv.TelemetrySDKNameKey.String("hypertrace"),
		semconv.TelemetrySDKVersionKey.String(version.Version),
	}
)

type ServiceOption func(*ServiceOptions)

type ServiceOptions struct {
	headers            map[string]string
	grpcConn           *grpc.ClientConn
	systemMetricPrefix string
}

func WithHeaders(headers map[string]string) ServiceOption {
	return func(opts *ServiceOptions) {
		if opts.headers == nil {
			opts.headers = make(map[string]string)
		}
		maps.Copy(opts.headers, headers)
	}
}

// Please ref https://pkg.go.dev/go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc#WithGRPCConn
// To create the grpc connection with same logic as goagent please use CreateGrpcConn
func WithGrpcConn(conn *grpc.ClientConn) ServiceOption {
	return func(opts *ServiceOptions) {
		opts.grpcConn = conn
	}
}

func WithSystemMetricPrefix(prefix string) ServiceOption {
	return func(opts *ServiceOptions) {
		opts.systemMetricPrefix = prefix
	}
}

// Can be used for external clients to reference the underlying connection for otlp grpc exporter
func CreateGrpcConn(cfg *config.AgentConfig) (*grpc.ClientConn, error) {
	endpoint := removeProtocolPrefixForOTLP(cfg.GetReporting().GetEndpoint().GetValue())

	dialOpts := []grpc.DialOption{}

	if !cfg.GetReporting().GetSecure().GetValue() {
		dialOpts = append(dialOpts, grpc.WithTransportCredentials(insecure.NewCredentials()))
	} else {
		certFile := cfg.GetReporting().GetCertFile().GetValue()
		if len(certFile) > 0 {
			tlsCredentials, err := credentials.NewClientTLSFromFile(certFile, "")
			if err != nil {
				return nil, fmt.Errorf("error creating TLS credentials from cert path %s: %v", certFile, err)
			}
			dialOpts = append(dialOpts, grpc.WithTransportCredentials(tlsCredentials))
		} else {
			// Default to system certs
			dialOpts = append(dialOpts, grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12})))
		}
	}

	if cfg.Reporting.GetEnableGrpcLoadbalancing().GetValue() {
		resolver.SetDefaultScheme("dns")
		dialOpts = append(dialOpts, grpc.WithDefaultServiceConfig(`{"loadBalancingConfig": [ { "round_robin": {} } ]}`))
	}

	token := cfg.GetReporting().GetToken().GetValue()
	if token != "" {
		dialOpts = append(dialOpts,
			grpc.WithUnaryInterceptor(headerUnaryClientInterceptor(tracaebleaiAgentTokenKey, token)),
			grpc.WithStreamInterceptor(headerStreamClientInterceptor(tracaebleaiAgentTokenKey, token)),
		)
	}

	conn, err := grpc.NewClient(endpoint, dialOpts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create gRPC connection to %s: %v", endpoint, err)
	}

	return conn, nil
}

func headerUnaryClientInterceptor(k, v string) grpc.UnaryClientInterceptor {
	return func(
		ctx context.Context,
		method string,
		req, reply any,
		cc *grpc.ClientConn,
		invoker grpc.UnaryInvoker,
		opts ...grpc.CallOption,
	) error {
		ctx = metadata.AppendToOutgoingContext(ctx, k, v)
		return invoker(ctx, method, req, reply, cc, opts...)
	}
}

func headerStreamClientInterceptor(k, v string) grpc.StreamClientInterceptor {
	return func(
		ctx context.Context,
		desc *grpc.StreamDesc,
		cc *grpc.ClientConn,
		method string,
		streamer grpc.Streamer,
		opts ...grpc.CallOption,
	) (grpc.ClientStream, error) {
		ctx = metadata.AppendToOutgoingContext(ctx, k, v)
		return streamer(ctx, desc, cc, method, opts...)
	}
}

func makePropagator(formats []config.PropagationFormat) propagation.TextMapPropagator {
	var propagators []propagation.TextMapPropagator
	for _, format := range formats {
		switch format {
		case config.PropagationFormat_B3:
			// We set B3MultipleHeader in here but ideally we should use both.
			propagators = append(propagators, b3.New(b3.WithInjectEncoding(b3.B3MultipleHeader|b3.B3SingleHeader)))
		case config.PropagationFormat_TRACECONTEXT:
			propagators = append(propagators, propagation.TraceContext{})
		}
	}
	if len(propagators) == 0 {
		return propagation.TraceContext{}
	}
	return propagation.NewCompositeTextMapPropagator(propagators...)
}

// removeProtocolPrefixForOTLP removes the prefix protocol as grpc exporter
// will reject it with error "too many colons in address"
func removeProtocolPrefixForOTLP(endpoint string) string {
	pieces := strings.SplitN(endpoint, "://", 2)
	if len(pieces) == 1 {
		return endpoint
	}

	return pieces[1]
}

func makeMetricsExporterFactory(cfg *config.AgentConfig) func(opts ...ServiceOption) (metric.Exporter, error) {
	// We are only supporting logging and otlp metric exporters for now. We will add support for prometheus
	// metrics later
	switch cfg.Reporting.MetricReporterType {
	case config.MetricReporterType_METRIC_REPORTER_TYPE_LOGGING:
		// stdout exporter
		// currently only ServiceOption is WithHeaders so noop-ing ServiceOption for stdout for now
		return func(_ ...ServiceOption) (metric.Exporter, error) {
			// TODO: Define if endpoint could be a filepath to write into a file.
			return stdoutmetric.New()
		}
	default:
		if cfg.Reporting.TraceReporterType == config.TraceReporterType_OTLP_HTTP {
			endpoint := cfg.GetReporting().GetMetricEndpoint().GetValue()
			if len(endpoint) == 0 {
				endpoint = cfg.GetReporting().GetEndpoint().GetValue()
			}

			standardOpts := []otlpmetrichttp.Option{
				otlpmetrichttp.WithEndpoint(endpoint),
			}

			if !cfg.GetReporting().GetSecure().GetValue() {
				standardOpts = append(standardOpts, otlpmetrichttp.WithInsecure())
			}

			certFile := cfg.GetReporting().GetCertFile().GetValue()
			if len(certFile) > 0 {
				standardOpts = append(standardOpts, otlpmetrichttp.WithTLSClientConfig(createTLSConfig(cfg.GetReporting())))
			}

			if cfg.GetReporting().GetCompressionType() == config.CompressionType_COMPRESSION_TYPE_GZIP {
				standardOpts = append(standardOpts, otlpmetrichttp.WithCompression(otlpmetrichttp.GzipCompression))
			}

			return func(opts ...ServiceOption) (metric.Exporter, error) {
				serviceOpts := &ServiceOptions{
					headers: make(map[string]string),
				}
				for _, opt := range opts {
					opt(serviceOpts)
				}

				if cfg.GetReporting().GetToken().GetValue() != "" {
					serviceOpts.headers[tracaebleaiAgentTokenKey] = cfg.GetReporting().GetToken().GetValue()
				}

				finalOpts := append([]otlpmetrichttp.Option{}, standardOpts...)
				finalOpts = append(finalOpts, otlpmetrichttp.WithHeaders(serviceOpts.headers))

				return otlpmetrichttp.New(context.Background(), finalOpts...)
			}
		}

		return func(opts ...ServiceOption) (metric.Exporter, error) {
			endpoint := cfg.GetReporting().GetMetricEndpoint().GetValue()
			if len(endpoint) == 0 {
				endpoint = cfg.GetReporting().GetEndpoint().GetValue()
			}

			serviceOpts := &ServiceOptions{
				headers: make(map[string]string),
			}
			for _, opt := range opts {
				opt(serviceOpts)
			}

			if cfg.GetReporting().GetToken().GetValue() != "" {
				serviceOpts.headers[tracaebleaiAgentTokenKey] = cfg.GetReporting().GetToken().GetValue()
			}

			metricOpts := []otlpmetricgrpc.Option{
				otlpmetricgrpc.WithEndpoint(removeProtocolPrefixForOTLP(endpoint)),
				otlpmetricgrpc.WithHeaders(serviceOpts.headers),
			}

			if cfg.GetReporting().GetCompressionType() == config.CompressionType_COMPRESSION_TYPE_GZIP {
				metricOpts = append(metricOpts, otlpmetricgrpc.WithCompressor(gzipStr))
			}

			if !cfg.GetReporting().GetSecure().GetValue() {
				metricOpts = append(metricOpts, otlpmetricgrpc.WithInsecure())
			}

			certFile := cfg.GetReporting().GetCertFile().GetValue()
			if len(certFile) > 0 {
				if tlsCredentials, err := credentials.NewClientTLSFromFile(certFile, ""); err == nil {
					metricOpts = append(metricOpts, otlpmetricgrpc.WithTLSCredentials(tlsCredentials))
				} else {
					log.Printf("error while creating tls credentials from cert path %s: %v", certFile, err)
				}
			}

			if cfg.Reporting.GetEnableGrpcLoadbalancing().GetValue() {
				resolver.SetDefaultScheme("dns")
				metricOpts = append(metricOpts, otlpmetricgrpc.WithServiceConfig(`{"loadBalancingConfig": [ { "round_robin": {} } ]}`))
			}

			if serviceOpts.grpcConn != nil {
				metricOpts = append(metricOpts, otlpmetricgrpc.WithGRPCConn(serviceOpts.grpcConn))
			}

			return otlpmetricgrpc.New(context.Background(), metricOpts...)
		}
	}
}

func makeExporterFactory(cfg *config.AgentConfig) func(serviceOpts ...ServiceOption) (sdktrace.SpanExporter, error) {
	switch cfg.Reporting.TraceReporterType {
	case config.TraceReporterType_ZIPKIN:
		client := &http.Client{
			Transport: &http.Transport{
				TLSClientConfig: createTLSConfig(cfg.GetReporting()),
			},
		}

		return func(opts ...ServiceOption) (sdktrace.SpanExporter, error) {
			serviceOpts := &ServiceOptions{
				headers: make(map[string]string),
			}
			for _, opt := range opts {
				opt(serviceOpts)
			}

			if cfg.GetReporting().GetToken().GetValue() != "" {
				serviceOpts.headers[tracaebleaiAgentTokenKey] = cfg.GetReporting().GetToken().GetValue()
			}

			return zipkin.New(
				cfg.GetReporting().GetEndpoint().GetValue(),
				zipkin.WithClient(client),
				zipkin.WithHeaders(serviceOpts.headers),
			)
		}

	case config.TraceReporterType_LOGGING:
		return func(opts ...ServiceOption) (sdktrace.SpanExporter, error) {
			// TODO: Define if endpoint could be a filepath to write into a file.
			return stdouttrace.New(stdouttrace.WithPrettyPrint())
		}

	case config.TraceReporterType_OTLP_HTTP:
		standardOpts := []otlphttp.Option{
			otlphttp.WithEndpoint(cfg.GetReporting().GetEndpoint().GetValue()),
		}

		if !cfg.GetReporting().GetSecure().GetValue() {
			standardOpts = append(standardOpts, otlphttp.WithInsecure())
		}

		certFile := cfg.GetReporting().GetCertFile().GetValue()
		if len(certFile) > 0 {
			standardOpts = append(standardOpts, otlphttp.WithTLSClientConfig(createTLSConfig(cfg.GetReporting())))
		}

		if cfg.GetReporting().GetCompressionType() == config.CompressionType_COMPRESSION_TYPE_GZIP {
			standardOpts = append(standardOpts, otlphttp.WithCompression(otlphttp.GzipCompression))
		}

		return func(opts ...ServiceOption) (sdktrace.SpanExporter, error) {
			serviceOpts := &ServiceOptions{
				headers: make(map[string]string),
			}
			for _, opt := range opts {
				opt(serviceOpts)
			}

			if cfg.GetReporting().GetToken().GetValue() != "" {
				serviceOpts.headers[tracaebleaiAgentTokenKey] = cfg.GetReporting().GetToken().GetValue()
			}

			finalOpts := append([]otlphttp.Option{}, standardOpts...)
			finalOpts = append(finalOpts, otlphttp.WithHeaders(serviceOpts.headers))

			return otlphttp.New(context.Background(), finalOpts...)
		}

	default: // OTLP GRPC
		standardOpts := []otlpgrpc.Option{
			otlpgrpc.WithEndpoint(removeProtocolPrefixForOTLP(cfg.GetReporting().GetEndpoint().GetValue())),
		}

		if !cfg.GetReporting().GetSecure().GetValue() {
			standardOpts = append(standardOpts, otlpgrpc.WithInsecure())
		}

		certFile := cfg.GetReporting().GetCertFile().GetValue()
		if len(certFile) > 0 {
			if tlsCredentials, err := credentials.NewClientTLSFromFile(certFile, ""); err == nil {
				standardOpts = append(standardOpts, otlpgrpc.WithTLSCredentials(tlsCredentials))
			} else {
				log.Printf("error while creating tls credentials from cert path %s: %v", certFile, err)
			}
		}

		if cfg.Reporting.GetEnableGrpcLoadbalancing().GetValue() {
			resolver.SetDefaultScheme("dns")
			standardOpts = append(standardOpts, otlpgrpc.WithServiceConfig(`{"loadBalancingConfig": [ { "round_robin": {} } ]}`))
		}

		if cfg.GetReporting().GetCompressionType() == config.CompressionType_COMPRESSION_TYPE_GZIP {
			standardOpts = append(standardOpts, otlpgrpc.WithCompressor(gzipStr))
		}

		return func(opts ...ServiceOption) (sdktrace.SpanExporter, error) {
			// Process options
			serviceOpts := &ServiceOptions{
				headers: make(map[string]string),
			}
			for _, opt := range opts {
				opt(serviceOpts)
			}

			if cfg.GetReporting().GetToken().GetValue() != "" {
				serviceOpts.headers[tracaebleaiAgentTokenKey] = cfg.GetReporting().GetToken().GetValue()
			}

			finalOpts := append([]otlpgrpc.Option{}, standardOpts...)
			finalOpts = append(finalOpts, otlpgrpc.WithHeaders(serviceOpts.headers))

			// Important: gRPC connection takes precedence over other connection based options
			if serviceOpts.grpcConn != nil {
				finalOpts = append(finalOpts, otlpgrpc.WithGRPCConn(serviceOpts.grpcConn))
			}

			return otlptrace.New(
				context.Background(),
				otlpgrpc.NewClient(finalOpts...),
			)
		}
	}
}

func makeConfigFactory(cfg *config.AgentConfig) func() *config.AgentConfig {
	return func() *config.AgentConfig {
		return cfg
	}
}

func createTLSConfig(reportingCfg *config.Reporting) *tls.Config {
	tlsConfig := &tls.Config{
		MinVersion: tls.VersionTLS12,
	}
	tlsConfig.InsecureSkipVerify = !reportingCfg.GetSecure().GetValue()
	certFile := reportingCfg.GetCertFile().GetValue()
	if len(certFile) > 0 {
		tlsConfig.RootCAs = createCaCertPoolFromFile(certFile)
	}

	return tlsConfig
}

// createCaCertPoolFromFile creates a CA Cert Pool from a file path containing
// a raw CA certificate to verify a server certificate. The file path is the
// reporting.cert_file config value.
func createCaCertPoolFromFile(certFile string) *x509.CertPool {
	certBytes, err := os.ReadFile(filepath.Clean(certFile))
	if err != nil {
		log.Printf("error while reading cert path: %v", err)
		return nil
	}
	cp := x509.NewCertPool()
	if ok := cp.AppendCertsFromPEM(certBytes); !ok {
		log.Printf("error while configuring tls: failed to append certificate to the cert pool")
		return nil
	}

	return cp
}

// Init initializes opentelemetry tracing and returns a shutdown function to flush data immediately
// on a termination signal.
func Init(cfg *config.AgentConfig, opts ...ServiceOption) func() {
	return InitWithSpanProcessorWrapper(cfg, nil, versionInfoAttributes, opts...)
}

// InitWithSpanProcessorWrapper initializes opentelemetry tracing with a wrapper over span processor
// and returns a shutdown function to flush data immediately on a termination signal.
func InitWithSpanProcessorWrapper(cfg *config.AgentConfig, wrapper SpanProcessorWrapper,
	versionInfoAttrs []attribute.KeyValue, opts ...ServiceOption) func() {
	logger, err := zap.NewProduction()
	if err != nil {
		logger = nil
		log.Printf("error while creating default zap logger %v", err)
	}
	return InitWithSpanProcessorWrapperAndZap(cfg, wrapper, versionInfoAttrs, logger, opts...)
}

// InitWithSpanProcessorWrapperAndZap initializes opentelemetry tracing with a wrapper over span processor
// and returns a shutdown function to flush data immediately on a termination signal.
// Also sets opentelemetry internal errorhandler to the provider zap errorhandler
func InitWithSpanProcessorWrapperAndZap(cfg *config.AgentConfig, wrapper SpanProcessorWrapper,
	versionInfoAttrs []attribute.KeyValue, logger *zap.Logger, opts ...ServiceOption) func() {
	mu.Lock()
	defer mu.Unlock()
	if initialized {
		return func() {}
	}
	sdkconfig.InitConfig(cfg)
	identifier.SetServiceInstanceID(cfg.GetResourceAttributes())

	enabled = cfg.GetEnabled().Value
	if !enabled {
		initialized = true
		otel.SetTracerProvider(noop.NewTracerProvider())
		// even if the tracer isn't enabled, propagation is still enabled
		// to not break the full workflow of the tracing system. Even
		// if this service will not report spans and the trace might look
		// broken, spans can still be grouped by trace ID.
		otel.SetTextMapPropagator(makePropagator(cfg.PropagationFormats))
		return func() {
			initialized = false
			sdkconfig.ResetConfig()
		}
	}

	// initialize logs
	logsShutdownFn := initializeLogs(cfg, versionInfoAttrs, opts...)
	if logger != nil {
		logExportCore := otelzap.NewZapCore("hypertrace", cfg.GetTelemetry().GetLogs(), global.GetLoggerProvider())

		logger = zap.New(zapcore.NewTee(logger.Core(), logExportCore))
		_ = zap.ReplaceGlobals(logger)

		// initialize opentelemetry's internal logger
		logr := zapr.NewLogger(logger)
		otel.SetLogger(logr)

		// initialize opentelemetry's internal error handler
		errorhandler.Init(logger)
	}

	// Initialize metrics
	metricsShutdownFn := initializeMetrics(cfg, versionInfoAttrs, opts...)

	exporterFactory = makeExporterFactory(cfg)
	configFactory = makeConfigFactory(cfg)

	exporter, err := exporterFactory(opts...)

	if err != nil {
		log.Fatal(err)
	}

	sp := createSpanProcessor(cfg, exporter)
	if wrapper != nil {
		sp = &spanProcessorWithWrapper{wrapper, sp}
	}

	resources, err := resource.New(
		context.Background(),
		resource.WithAttributes(createResources(getResourceAttrsWithServiceName(cfg.ResourceAttributes, cfg.GetServiceName().GetValue()),
			versionInfoAttrs)...),
	)
	if err != nil {
		log.Fatal(err)
	}
	sampler := sdktrace.AlwaysSample()

	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(sampler),
		sdktrace.WithSpanProcessor(sp),
		sdktrace.WithResource(resources),
	)
	otel.SetTracerProvider(tp)

	otel.SetTextMapPropagator(makePropagator(cfg.PropagationFormats))

	traceProviders = make(map[string]*sdktrace.TracerProvider)
	globalSampler = sampler
	initialized = true

	startSpanFn := startSpan(func() trace.TracerProvider {
		return tp
	})

	// Startup span
	if cfg.GetTelemetry().GetStartupSpanEnabled().GetValue() {
		_, span, ender := startSpanFn(context.Background(), "startup", &sdk.SpanOptions{})
		span.SetAttribute("hypertrace.agent.startup", true)
		ender()
	}

	return func() {
		ShutDownTracers()
		BackgroundTracerProviderShutdown(tp, metricsShutdownFn, logsShutdownFn)
	}
}

func BackgroundTracerProviderShutdown(tp *sdktrace.TracerProvider, metricsShutdownFn func(), logsShutdownFn func()) {
	mu.Lock()
	defer mu.Unlock()
	err := tp.Shutdown(context.Background())
	if err != nil {
		log.Printf("error while shutting down default tracer provider: %v\n", err)
	}

	metricsShutdownFn()
	logsShutdownFn()
	initialized = false
	enabled = false
	sdkconfig.ResetConfig()
}

func ShutDownTracers() {
	mu.Lock()
	defer mu.Unlock()
	for key, tracerProvider := range traceProviders {
		err := tracerProvider.Shutdown(context.Background())
		if err != nil {
			log.Printf("error while shutting down tracer provider: %v\n", err)
		}
		delete(traceProviders, key)
	}
	traceProviders = map[string]*sdktrace.TracerProvider{}
}

func createResources(resources map[string]string,
	versionInfo []attribute.KeyValue) []attribute.KeyValue {
	retValues := []attribute.KeyValue{
		semconv.TelemetrySDKLanguageGo,
	}

	retValues = append(retValues, versionInfo...)
	if id, found := resources[identifier.ServiceInstanceIDKey]; !found || len(id) == 0 {
		retValues = append(retValues, identifier.ServiceInstanceKeyValue)
	}
	for k, v := range resources {
		retValues = append(retValues, attribute.String(k, v))
	}
	return retValues
}

// RegisterService creates tracerprovider for a new service (represented via a unique key) and returns a func which can be used to create spans and the TracerProvider
func RegisterService(key string, resourceAttributes map[string]string, opts ...ServiceOption) (sdk.StartSpan, trace.TracerProvider, error) {
	return RegisterServiceWithSpanProcessorWrapper(key, resourceAttributes, nil, versionInfoAttributes, opts...)
}

// RegisterServiceWithSpanProcessorWrapper creates a tracerprovider for a new service (represented via a unique key) with a wrapper over opentelemetry span processor
// and returns a func which can be used to create spans and the TracerProvider
func RegisterServiceWithSpanProcessorWrapper(key string, resourceAttributes map[string]string,
	wrapper SpanProcessorWrapper, versionInfoAttrs []attribute.KeyValue, opts ...ServiceOption) (sdk.StartSpan, trace.TracerProvider, error) {

	mu.Lock()
	defer mu.Unlock()
	if !initialized {
		return nil, noop.NewTracerProvider(), fmt.Errorf("hypertrace hadn't been initialized")
	}

	if !enabled {
		return NoopStartSpan, noop.NewTracerProvider(), nil
	}

	if _, ok := traceProviders[key]; ok {
		return nil, noop.NewTracerProvider(), fmt.Errorf("key %v is already used for initialization", key)
	}
	spanStarter, tp := createTracerProvider(resourceAttributes, versionInfoAttrs, wrapper, opts...)
	sdkTp, ok := tp.(*sdktrace.TracerProvider)
	if !ok {
		return nil, tp, nil
	}

	traceProviders[key] = sdkTp
	return spanStarter, tp, nil
}

func CreateTracerProvider(resourceAttributes map[string]string,
	wrapper SpanProcessorWrapper, versionInfoAttrs []attribute.KeyValue, opts ...ServiceOption) (sdk.StartSpan, trace.TracerProvider, error) {
	mu.Lock()
	defer mu.Unlock()
	if !initialized {
		return nil, noop.NewTracerProvider(), fmt.Errorf("hypertrace hadn't been initialized")
	}

	if !enabled {
		return NoopStartSpan, noop.NewTracerProvider(), nil
	}
	spanStarter, tp := createTracerProvider(resourceAttributes, versionInfoAttrs, wrapper, opts...)
	return spanStarter, tp, nil
}

func createTracerProvider(resourceAttributes map[string]string, versionInfoAttrs []attribute.KeyValue,
	wrapper SpanProcessorWrapper, opts ...ServiceOption) (sdk.StartSpan, trace.TracerProvider) {
	exporter, err := exporterFactory(opts...)
	if err != nil {
		log.Fatal(err)
	}

	sp := createSpanProcessor(configFactory(), exporter)
	if wrapper != nil {
		sp = &spanProcessorWithWrapper{wrapper, sp}
	}

	resources, err := resource.New(
		context.Background(),
		resource.WithAttributes(createResources(resourceAttributes, versionInfoAttrs)...),
	)
	if err != nil {
		log.Fatal(err)
	}
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(globalSampler),
		sdktrace.WithSpanProcessor(sp),
		sdktrace.WithResource(resources),
	)
	return startSpan(func() trace.TracerProvider {
		return tp
	}), tp
}

// NewZapCore returns a new [zapcore.Core] which exports the logs to the configured exporter
func NewZapCore(name string, cfg *config.LogsExport) zapcore.Core {
	return otelzap.NewZapCore(name, cfg, global.GetLoggerProvider())
}

func initializeMetrics(cfg *config.AgentConfig, versionInfoAttrs []attribute.KeyValue, opts ...ServiceOption) func() {
	if shouldDisableMetrics(cfg) {
		return func() {}
	}

	metricsExporterFactory := makeMetricsExporterFactory(cfg)
	metricsExporter, err := metricsExporterFactory(opts...)
	if err != nil {
		log.Fatal(err)
	}
	periodicReader := metric.NewPeriodicReader(metricsExporter)

	resourceKvps := createResources(getResourceAttrsWithServiceName(cfg.ResourceAttributes, cfg.GetServiceName().GetValue()), versionInfoAttrs)
	resourceKvps = append(resourceKvps, identifier.ServiceInstanceKeyValue)
	metricResources, err := resource.New(context.Background(), resource.WithAttributes(resourceKvps...))
	if err != nil {
		log.Fatal(err)
	}
	meterProvider := metric.NewMeterProvider(metric.WithReader(periodicReader), metric.WithResource(metricResources))
	otel.SetMeterProvider(meterProvider)

	serviceOpts := &ServiceOptions{}
	for _, opt := range opts {
		opt(serviceOpts)
	}
	metrics.InitializeSystemMetrics(serviceOpts.systemMetricPrefix)
	return func() {
		err = meterProvider.Shutdown(context.Background())
		if err != nil {
			log.Printf("an error while calling metrics provider shutdown: %v", err)
		}
		err := periodicReader.Shutdown(context.Background())
		if err != nil {
			log.Printf("an error while calling metrics reader shutdown: %v", err)
		}
	}
}

func shouldDisableMetrics(cfg *config.AgentConfig) bool {
	if cfg.GetTelemetry() == nil || !cfg.GetTelemetry().GetMetricsEnabled().GetValue() {
		return true
	}

	if cfg.GetReporting() == nil {
		return true
	}

	reporterType := cfg.GetReporting().GetTraceReporterType()
	if reporterType == config.TraceReporterType_OTLP || reporterType == config.TraceReporterType_OTLP_HTTP {
		// OTLP and OTLP/HTTP use reporting.endpoint for metrics when metric_endpoint is unset.
		if len(cfg.GetReporting().GetEndpoint().GetValue()) == 0 {
			return true
		}
		return false
	}

	// Zipkin, logging, and other trace exporters require an explicit metrics endpoint.
	if len(cfg.GetReporting().GetMetricEndpoint().GetValue()) == 0 {
		return true
	}

	return false
}

func shouldUseCustomBatchSpanProcessor(cfg *config.AgentConfig) bool {
	return (cfg.GetGoagent() != nil && cfg.GetGoagent().GetUseCustomBsp().GetValue()) && // bsp enabled AND
		(cfg.GetTelemetry() != nil && cfg.GetTelemetry().GetMetricsEnabled().GetValue()) // metrics enabled
}

func createSpanProcessor(cfg *config.AgentConfig, exporter sdktrace.SpanExporter) sdktrace.SpanProcessor {
	if cfg == nil {
		return sdktrace.NewBatchSpanProcessor(exporter, sdktrace.WithBatchTimeout(batchTimeout))
	}

	if cfg.GetReporting() != nil && cfg.GetReporting().GetSpanProcessorType() == config.SpanProcessorType_SPAN_PROCESSOR_TYPE_SIMPLE {
		log.Printf("Using simple span processor")
		return sdktrace.NewSimpleSpanProcessor(exporter)
	}

	return modbsp.CreateBatchSpanProcessor(
		shouldUseCustomBatchSpanProcessor(cfg),
		exporter,
		sdktrace.WithBatchTimeout(batchTimeout),
	)
}

func getResourceAttrsWithServiceName(resourceMap map[string]string, serviceName string) map[string]string {
	if resourceMap == nil {
		resourceMap = make(map[string]string)
	}
	serviceNameKey := string(semconv.ServiceNameKey)
	if _, ok := resourceMap[serviceNameKey]; !ok && (len(serviceName) > 0) {
		resourceMap[serviceNameKey] = serviceName
	}

	return resourceMap
}

// SpanProcessorWrapper wraps otel span processor
// and is responsible to delegate calls to the wrapped processor
type SpanProcessorWrapper interface {
	OnStart(parent context.Context, s sdktrace.ReadWriteSpan, delegate sdktrace.SpanProcessor)
	OnEnd(s sdktrace.ReadOnlySpan, delegate sdktrace.SpanProcessor)
}

type spanProcessorWithWrapper struct {
	wrapper   SpanProcessorWrapper
	processor sdktrace.SpanProcessor
}

func (sp *spanProcessorWithWrapper) OnStart(parent context.Context, s sdktrace.ReadWriteSpan) {
	sp.wrapper.OnStart(parent, s, sp.processor)
}

func (sp *spanProcessorWithWrapper) OnEnd(s sdktrace.ReadOnlySpan) {
	sp.wrapper.OnEnd(s, sp.processor)
}

func (sp *spanProcessorWithWrapper) Shutdown(ctx context.Context) error {
	return sp.processor.Shutdown(ctx)
}

func (sp *spanProcessorWithWrapper) ForceFlush(ctx context.Context) error {
	return sp.processor.ForceFlush(ctx)
}
