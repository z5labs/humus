// Copyright (c) 2026 Z5Labs and Contributors
//
// This software is released under the MIT License.
// https://opensource.org/licenses/MIT

// Package grpcserver serves gRPC with humus's lifecycle.
//
// It is in the nested module github.com/z5labs/humus/grpc, which is
// always built against the core module in the same commit.
//
// [NewService] builds a [Service], in the end user's Init, from [Settings]
// the end user sources. The end user registers their generated services on
// it, as they would on a *grpc.Server, and returns it:
//
//	func Init(ctx context.Context, s *humus.Setup, h humus.Host) ([]humus.Service, error) {
//		settings, err := readSettings(ctx, s) // grpcserver.Settings, sourced with config.Struct
//		if err != nil {
//			return nil, err
//		}
//		unary, stream, err := grpcauth.Interceptors(s, grpcauth.Default(auth.Require(bearer)))
//		if err != nil {
//			return nil, err
//		}
//		svc, err := grpcserver.NewService(ctx, s, h, settings, unary, stream)
//		if err != nil {
//			return nil, err
//		}
//		cartpb.RegisterCartServiceServer(svc, carts)
//		return []humus.Service{svc}, nil
//	}
//
// Here bearer is the end user's auth.Bearer scheme. grpcauth.Interceptors
// returns a unary and a stream interceptor that serve an RPC only when it
// meets its method's requirement, here a token bearer verifies. They are
// options like any other, as the Options section below describes.
//
// NewService listens on the address through the [Network] it is given,
// such as Init's host, so a port that is already taken fails Init, and a
// connection that arrives before Serve waits in the backlog. If Init fails after NewService, the listener
// is closed by a function NewService registers with the Setup's OnStop.
//
// # Main and its defaults
//
// [Main] runs the end user's Init with the defaults a gRPC server behind a
// Kubernetes Service needs. It is humus.Main with [Defaults] applied before
// the end user's options, and does nothing else:
//
//	func main() {
//		grpcserver.Main(Init, humus.WithTelemetry(buildTelemetry))
//	}
//
// The package exports no App. The end user's Init builds the Service with
// NewService, registers their services on it, and returns it, along with
// any other Service the process runs, such as a Kafka consumer next to the
// gRPC server. Main runs no health Service and serves no probes.
//
// Defaults sets two of humus.Main's defaults, and leaves the Host and the
// telemetry Builder as humus.Main's:
//
//   - The drain is humus.DrainDelay(5 * time.Second). Kubernetes removes a
//     terminating pod from a Service's endpoints asynchronously, so for a
//     while after SIGTERM, clients and load balancers still send RPCs and
//     open connections to the pod. The Service keeps serving through the
//     drain, so those RPCs are answered rather than refused, while the
//     endpoint removal reaches every node.
//   - The grace period is 15s. It gives unary RPCs, and stream handlers
//     ending on their contexts, time to finish once Shutdown has sent every
//     client a GOAWAY.
//
// With telemetry's 5s shutdown after them, the drain and the grace period
// add up to 25s, the budget humus.Main keeps within Kubernetes' default
// terminationGracePeriodSeconds of 30s.
//
// The end user's options come after Defaults, so they win:
// grpcserver.Main(Init, humus.WithShutdownGracePeriod(10*time.Second)) has a
// 10s grace period and still the 5s drain, and humus.WithDrain(nil) removes
// the drain. A drain and a grace period that add up to more than 25s need a
// terminationGracePeriodSeconds raised to match, or the kubelet kills the
// pod before shutdown finishes. An operator overrides both without a
// rebuild, with
// HUMUS_SHUTDOWN_GRACE_PERIOD and HUMUS_SHUTDOWN_DRAIN_DELAY, in the same
// manifest that sets terminationGracePeriodSeconds. A test runs the App on
// the same defaults with grpcservertest.Start, or by passing Defaults to
// humustest.Start with humustest.WithApp.
//
// Whether a process calls grpcserver.Main or humus.Main depends on what a
// load balancer routes to. A process uses grpcserver.Main when a load
// balancer, or a Kubernetes Service, routes RPCs to its gRPC server: that
// server needs the drain, even when the process also runs a job or a queue
// consumer. A process that no load balancer routes to, such as a job, calls
// humus.Main, with no drain.
//
// # TLS
//
// TLS is required. The Service serves gRPC with Settings.TLS and nothing in
// plain text. Its transport credentials are built from Settings.TLS and
// passed after the end user's options, and grpc-go keeps the last
// grpc.Creds it is given, so a grpc.Creds in opts, such as
// grpc.Creds(insecure.NewCredentials()), has no effect. A plaintext client
// fails to connect.
//
// # Options
//
// Everything about the server that isn't a setting is a grpc.ServerOption
// the end user passes to NewService: their interceptors, keepalive
// parameters, message size limits, a second stats handler. They come after
// humus's own options, and grpc-go keeps one value of some options and
// chains others:
//
//   - An option that chains, such as grpc.ChainUnaryInterceptor or
//     grpc.ChainStreamInterceptor, adds the end user's interceptors inside
//     humus's, so humus's run first.
//   - An option that grpc-go keeps one value of, such as
//     grpc.MaxRecvMsgSize, replaces humus's.
//   - grpc.WaitForHandlers(false) replaces humus's
//     grpc.WaitForHandlers(true), and lets a handler outlive Shutdown. That
//     breaks the humus.Service contract, and humustest.TestService reports
//     the handler's goroutine as a leak.
//
// # Registration
//
// [Service.RegisterService] must be called before Serve, as with a
// *grpc.Server. grpc-go exits the process on three registration mistakes:
// a registration after Serve, a service registered twice, and an
// implementation that doesn't implement the service's interface. The
// Service checks for the same three first, and panics instead, with the
// service's name in the message. All three are programming errors, so the
// panic fails the end user's Init in the first test or the first start,
// without leaving the process through os.Exit.
//
// # Reflection
//
// The Service registers no server reflection: reflection exposes the
// service's schema to anyone who can reach its port. An end user who wants
// it registers it in their Init, which [Service.GetServiceInfo] makes work:
//
//	reflection.Register(svc)
//
// # Shutdown
//
// The Service follows the two shutdown signals of a humus App:
//
//   - Serve's context being done changes nothing. The Service keeps serving
//     connections and RPCs through the App's drain, while a load balancer
//     stops sending it traffic.
//   - Shutdown calls GracefulStop. It stops accepting connections, sends
//     every client a GOAWAY, so that clients open new connections
//     elsewhere, and waits for the RPCs in flight to finish. gRPC
//     connections are long-lived, and the GOAWAY is what moves a client off
//     a terminating pod. Once a connection has sent its GOAWAY, Shutdown
//     ends every stream on it, as Streams at shutdown describes. It closes
//     the connection of a client that has stopped receiving after half of
//     the grace period. When the grace period runs out first, Shutdown
//     calls Stop, which closes every connection and cancels every RPC's
//     context, waits for every handler to return, and the App exits with a
//     *humus.GracePeriodError.
//
// grpc-go sends no GOAWAY, and doesn't stop, until every connection it has
// accepted has finished its TLS handshake, which it allows two minutes by
// default. So Shutdown first closes every connection still in its
// handshake, and every connection accepted after. Such a connection
// carries no RPC yet, and its client dials again, and reaches another pod.
//
// A handler should return once its context is done. With
// grpc.WaitForHandlers(true), which humus sets, Stop waits for every
// handler, so a handler that ignores its context holds the App up past the
// grace period.
//
// # Streams at shutdown
//
// A stream that runs until its client leaves, such as a subscription,
// would hold GracefulStop up until the grace period, and every deployment
// would exit 1. So Shutdown ends every stream, with a status the client
// can act on. A stream interceptor of humus's, inside the one that
// recovers panics and outside the end user's, gives every streaming RPC's
// handler a context of its own, derived from the RPC's, which Shutdown
// cancels. That covers server, client and bidirectional streams. Once a
// connection has sent its client a GOAWAY, whatever state the other
// connections are in:
//
//   - Shutdown cancels the context of every stream in flight on it. A stream
//     that starts after that gets a context that is already cancelled;
//   - when a handler then returns nil, an error that is context.Canceled,
//     or a status with codes.Canceled, the stream ends with codes.Unavailable
//     and the message "server is shutting down". Without that, grpc-go
//     would end it with Canceled, and a handler that returned nil, such as
//     a download cut short, would end its stream with OK;
//   - a handler that returns a status of its own, such as Aborted with
//     details, keeps it;
//   - unary RPCs are not cancelled. They finish within the grace period.
//
// GracefulStop keeps each connection open until its streams have ended,
// so the status reaches the client, in the stream's trailers. The trailers
// follow the GOAWAY on the connection, so the client has read the GOAWAY by
// the time its stream ends, and a stream it opens again at once goes over a
// new connection. Unavailable is gRPC's code for a condition the client
// corrects by retrying:
//
//	resp, err := stream.Recv()
//	if status.Code(err) == codes.Unavailable {
//		// The server is going away. Reconnect: the new stream lands on another pod.
//	}
//
// A grpcclient Client's circuit breaker ignores a stream that ends with
// Unavailable, however many end at once, so a rollout doesn't open the
// breaker of a client whose streams it ends, and the client's reconnect
// goes through.
//
// The streams are cancelled at Shutdown, after the drain, and not when
// Serve's context is done. During the drain, a load balancer may still
// route a client that reconnects back to this pod.
//
// A client that has stopped receiving can't be sent that status. Its
// flow-control window, or its full socket, holds back the responses it
// hasn't received, and the status waits behind them. A handler in Send waits
// for the client too, and doesn't see its context. So Shutdown gives such a
// client half of the grace period, 7.5s of the default 15s, and then closes
// its connection:
//
//   - the wait starts once no handler is running on the connection, but for
//     those of streams in Send, so a unary RPC on it still finishes. It is
//     half of what is left of the grace period by then;
//   - the wait starts again each time the connection sends part of a
//     response, so a client that is only slow to receive isn't cut off;
//   - a client that receives again before the wait is over gets the
//     responses, and then "server is shutting down". One that receives
//     after it gets what had reached it, and then Unavailable, with
//     grpc-go's message for a lost connection;
//   - a handler in Send gets an error from it, and its context is done;
//   - a connection that can't send even its GOAWAY, because its socket is
//     full, has the contexts of its streams cancelled after the same wait.
//
// The App then exits 0. A handler that sends in a loop looks at its context
// between sends: to a client that is receiving, Send keeps succeeding.
//
// A handler sees the shutdown through its context, and the Service doesn't
// make Recv return when that context is cancelled. A handler that is
// blocked in Recv, waiting for its client's next message, sees the
// shutdown only when the client sends, or when Stop closes the connection
// at the end of the grace period. A handler that has to notice shutdown
// while it waits receives in a goroutine and selects on its context, as
// it would for any call that takes no context.
//
// otelgrpc marks the span of each stream ended this way Error, as it does
// for every Unavailable, so a rollout records one error span for each
// stream that was open. That is accurate: the server ended those streams.
//
// # Telemetry
//
// The Service takes everything from the Setup's telemetry and never reads
// or sets OpenTelemetry's globals. One of humus's options is a stats
// handler, OpenTelemetry's gRPC instrumentation, otelgrpc, given the
// TracerProvider, the MeterProvider and the Propagator of s.Telemetry:
//
//	grpc.StatsHandler(otelgrpc.NewServerHandler(
//		otelgrpc.WithTracerProvider(s.Telemetry.TracerProvider),
//		otelgrpc.WithMeterProvider(s.Telemetry.MeterProvider),
//		otelgrpc.WithPropagators(s.Telemetry.Propagator),
//	))
//
// Each RPC gets one server span, named after the method without its
// leading slash, such as "cart.v1.CartService/AddItem". Its parent is the
// trace context the RPC's metadata brought in, extracted with the Setup's
// propagator, so an RPC joins its caller's trace. The propagator comes from
// the telemetry Builder, and it decides which metadata carries the trace
// context: traceparent and tracestate, and baggage, with the default one.
// The span carries the attributes of OpenTelemetry's RPC semantic
// conventions, among them rpc.system.name, rpc.method, server.port and
// rpc.status_code. Its status is Error for the codes those
// conventions count as server errors, Unknown, DeadlineExceeded,
// Unimplemented, Internal, Unavailable and DataLoss, and is left unset for
// every other code, such as NotFound, which is the caller's error rather
// than the server's.
//
// Each RPC also records the histogram rpc.server.call.duration on the
// Setup's MeterProvider, in otelgrpc's instrumentation scope.
//
// The names above are those of the stable RPC conventions, which otelgrpc
// uses unless OTEL_SEMCONV_STABILITY_OPT_IN, read from the real
// environment, not the Process's, asks for the old ones with rpc/old or
// rpc/dup.
//
// An end user who wants the metrics of gRFC A66, grpc-go's own
// OpenTelemetry metrics, passes them in opts as a second stats handler,
// which grpc-go calls after humus's:
//
//	grpcserver.NewService(ctx, s, h, settings, opentelemetry.ServerOption(opentelemetry.Options{
//		MetricsOptions: opentelemetry.MetricsOptions{MeterProvider: s.Telemetry.MeterProvider},
//	}))
//
// # Logging
//
// The Service writes no log record of its own but one for each panic, as
// described under Panics: the App already logs that it is serving,
// shutting down and stopped.
//
// grpc-go's own logger is an ambient leak. Its grpclog package reads
// GRPC_GO_LOG_SEVERITY_LEVEL, GRPC_GO_LOG_VERBOSITY_LEVEL and
// GRPC_GO_LOG_FORMATTER, and its internal/envconfig package reads its other
// GRPC_ variables, from the real environment, not the Process's, and it
// writes to the real standard error. Replacing it means
// grpclog.SetLoggerV2, which is global state, and humus sets none. An end
// user who wants grpc-go's logs in their telemetry sets the logger in main.
//
// # Panics
//
// A handler that panics fails only its own RPC. grpc-go recovers nothing,
// so the outermost of humus's interceptors, a unary and a stream one, do:
// they run inside the stats handler and outside the end user's
// interceptors, so the panic of an interceptor in opts is recovered too.
//
// The RPC fails with codes.Internal and the message "internal error", so
// the panic's value never reaches the client. A stream that had already
// sent messages ends with that status. The panic is recorded on the RPC's
// span as an exception event, and the span's status is Error, from the
// Internal code. One ERROR record, "RPC panicked", is emitted through the
// Setup's logger named github.com/z5labs/humus/grpc/grpcserver, in the
// RPC's context, so it carries the span's trace and span IDs. It has the
// attributes rpc.method, exception.type, exception.message and
// exception.stacktrace, the stack of the panic. Every other RPC, and the
// server, carry on.
//
// The cost is that of net/http's recovery: whatever the handler left
// half-changed stays that way. A lock it held is never released, and a
// structure it was updating is left as it was when it panicked, for the
// RPCs that come after.
//
// A panic in Settings.TrustScenario is handled the same way: it is
// recorded, and fails that RPC.
//
// Only RPCs are recovered. The lifecycle itself, the end user's Init and
// the Service's Serve and Shutdown, never recovers a panic.
//
// # Failure injection
//
// The Service strips the failure scenario an RPC carries from callers the
// end user hasn't chosen to trust, before any of the end user's code runs,
// so a caller on the internet can't make the service fail on purpose. It
// strips with the fault.Injector in the Setup's Faults, which the App
// builds from humus.WithFaults, in a unary and a stream interceptor that
// run inside humus's recovery and its streams interceptor, after otelgrpc
// has extracted the RPC's baggage, and before every interceptor of the end
// user's. An RPC it doesn't trust reaches the end user's interceptors and
// handler, unary or stream, with the scenario stripped from its context and
// every other baggage member kept, and the RPC's server span gets a
// humus.fit.strip event, with no attributes.
//
// Settings.TrustScenario decides which callers are trusted. It is given the
// RPC's context as it arrived, scenario and all, which holds the RPC's peer
// and its incoming metadata, and the RPC's full method, such as
// "/cart.CartService/AddItem". It reports whether the scenario reaches the
// end user's code. It is asked only about an RPC that carries a scenario,
// and only when the App has failure injection, so it costs nothing on any
// other RPC. When it is nil, the default, no caller is trusted, and every
// scenario is stripped: a server the end user hasn't decided about is a
// trust boundary. Without humus.WithFaults, nothing is stripped and
// TrustScenario is never asked.
//
// Trust needs nothing from authentication, such as grpcauth's
// interceptors, which run later, among the end user's. An RPC already
// carries what is needed to trust it, such as:
//
//   - a verified client certificate, in the credentials.TLSInfo of the
//     RPC's peer, such as one the service mesh issued;
//   - a listener only internal callers reach, such as a second Service on
//     an address the internet can't reach, whose TrustScenario returns
//     true;
//   - metadata that a gateway sets, and strips from outside callers.
//
// For example, a Service behind a mesh trusts a caller whose client
// certificate the mesh's CA verified:
//
//	settings.TLS.ClientAuth = tls.VerifyClientCertIfGiven
//	settings.TLS.ClientCAs = meshCAs
//	settings.TrustScenario = func(ctx context.Context, _ string) bool {
//		p, ok := peer.FromContext(ctx)
//		if !ok {
//			return false
//		}
//		info, ok := p.AuthInfo.(credentials.TLSInfo)
//		return ok && len(info.State.VerifiedChains) > 0
//	}
//
// A grpchealth.NewServer that the end user registers on the Service is
// behind the strip, like every other RPC. grpchealth's own Service is
// unchanged.
//
// # Settings
//
// [Settings] holds what an operator changes from one deployment to the
// next: the address to listen on, and the TLS config to serve with. Each
// of the two is a plain value with a check, [CheckAddr] and [CheckTLS],
// that reports what is wrong with a value without naming the field.
// TrustScenario is the one field that is set in code rather than sourced.
// The package reads no environment variable and no file: the end user
// sources the address and the TLS config in their Init, with whatever
// variable names they choose, and runs each field's check as they do:
//
//	settings, err := config.Struct(func(r *config.Resolver) grpcserver.Settings {
//		return grpcserver.Settings{
//			// No .Default: both fields are required, so an unset variable fails as not found.
//			Addr: r.Get(env("GRPC_ADDR").Validate(grpcserver.CheckAddr)),
//			TLS:  r.Get(env("GRPC_TLS_P12_FILE").Parse(readFile(h.Filesystem)).Parse(serverTLS).Validate(grpcserver.CheckTLS)),
//		}
//	}).Read(ctx)
//
// Here s is the Setup the end user's Init is given, and env, readFile and
// serverTLS are the end user's own helpers: env names a variable, readFile
// reads the file it names, and serverTLS builds a *tls.Config from what it
// read.
//
// Neither Addr nor TLS has a default. humus imposes no port, and serves
// nothing in plain text, so the end user always sources both, with no
// .Default in their chains. The package has no DefaultSettings: it would only return
// the zero Settings, whose Addr of "" and nil TLS both checks reject. A
// variable that isn't set fails as not found, and a value that fails its
// check fails Init, naming the variable, so the process exits 78.
package grpcserver
