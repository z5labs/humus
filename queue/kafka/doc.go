// Copyright (c) 2026 Z5Labs and Contributors
//
// This software is released under the MIT License.
// https://opensource.org/licenses/MIT

// Package kafka consumes and produces Kafka records with humus's lifecycle,
// implementing the contract of package queue with franz-go.
//
// It is in the nested module github.com/z5labs/humus/queue/kafka, so
// franz-go stays out of the module graph of end users who don't consume
// Kafka. The module is always built against the core module in the same
// commit.
//
// # Running on humus.Main
//
// The end user's Init sources the [Settings], builds the queue.Processor,
// and returns the [Service] that [NewService] builds:
//
//	func Init(ctx context.Context, s *humus.Setup, h humus.Host) ([]humus.Service, error) {
//		settings, err := readSettings(ctx, s) // kafka.Settings, sourced with config.Struct
//		if err != nil {
//			return nil, err
//		}
//		o := &orders{} // the end user's Processor, with a Handle method
//		svc, err := kafka.NewService(s, h, settings, queue.ProcessorFunc[kafka.Message](o.Handle))
//		if err != nil {
//			return nil, err
//		}
//		return []humus.Service{svc}, nil
//	}
//
// The Service runs on humus.Main's defaults, which are a consumer's: a 20s
// grace period, and no drain, because nothing load-balances a consumer. So
// the package has no App and no Main of its own. A Service has one Delivery
// and one Processor, and a Message carries its topic, so one Processor can
// dispatch on it. Two Delivery values are two Services with two group IDs,
// returned from one Init.
//
// NewService opens no connection. Serve builds the franz-go client, dials
// every broker through the [Network] NewService is given, such as Init's
// host, and joins the group.
//
// # Delivery
//
// Under [queue.AtLeastOnce], each partition processes a batch of records and
// then commits the last record it processed, which commits every record
// before it. A record is committed only once it and every earlier record of
// its partition were processed. A record whose processing failed, or was cut
// short by a crash, a rebalance or the grace period running out, is
// delivered again, so a Processor under AtLeastOnce must be idempotent.
//
// Under [queue.AtMostOnce], each partition commits a batch before it
// processes any of it, and then processes every record of the batch. A
// record is never processed twice, and the records of a batch are lost if
// the process stops before it has processed them. MaxPollRecords bounds a
// batch, and so how many records one crash can lose.
//
// # Order and concurrency
//
// Each assigned partition has one goroutine, which processes its records
// one at a time, in offset order. Partitions are processed concurrently, so
// the concurrency is the number of partitions assigned to the Service.
// Kafka orders a partition and not a topic, so records of different
// partitions are processed in no particular order.
//
// # Shutdown
//
// A Service gets the lifecycle's two signals. When Serve's context is done,
// or Shutdown is called, the Service stops polling, lets each partition's
// record in flight finish, commits, leaves the group and returns. Leaving
// makes the group rebalance at once, so the other members take the
// partitions without waiting for the session timeout. Under AtMostOnce, the
// record in flight is every record of the batch that was committed.
//
// The context Process is given keeps the values of Serve's context and is
// not cancelled when shutdown starts, so a Processor that honours it
// doesn't fail the record in flight on every SIGTERM. It is cancelled when
// Shutdown's context is done, which the lifecycle bounds by the grace
// period: then Shutdown cancels it and the leave, waits for Serve to return,
// and returns an error wrapping its context's error, which the lifecycle
// reports as a *humus.GracePeriodError. The records cut short are not
// committed.
//
// # Revocation and loss
//
// When the group rebalances and a partition moves to another member,
// franz-go revokes it first. The Service stops the partition, waits for its
// record in flight, commits, and only then lets the rebalance go on, so the
// partition's new owner starts after the last record this one processed.
// All of that has to fit in RebalanceTimeout.
//
// Which partitions a rebalance revokes depends on the assignor the group
// runs. The Service offers the group its Assignors, most preferred first,
// and the group runs the first one that every member offers, whichever
// Kafka client each member runs. Under [CooperativeStickyAssignor], the
// default, a rebalance revokes only the partitions that move (KIP-429).
// Under an eager assignor, [StickyAssignor], [RangeAssignor] or
// [RoundRobinAssignor], a rebalance revokes every partition the member
// holds, the ones it keeps as well as the ones that move, and hands them
// out again. So under an eager assignor RebalanceTimeout has to cover the
// record in flight of every partition the member holds, not only of those
// that move.
//
// When the member is fenced out of the group, another member may own its
// partitions already. However franz-go reports them, the Service stops them
// after their record in flight and commits nothing more for them, and their
// new owner processes their uncommitted records again. What keeps a commit
// of theirs from reaching Kafka depends on the group's protocol,
// [Settings].GroupProtocol.
//
// Under [ClassicProtocol], franz-go reports the partitions the member still
// holds as lost when Kafka refuses its heartbeat or, when it learns of the
// fence from a refused commit, its rejoin, and then rejoins the group as a
// new member. Under an eager assignor, the rebalance the member was fenced
// out in has revoked them already. Kafka checks a commit's member ID and
// generation, but not who owns the partition. So the Service sends a
// partition's commit only under the member ID the partition is held under:
// that of the rebalance that assigned it, or of a later one that kept it. A
// commit franz-go would send under another member ID, such as one called
// while franz-go rejoins and sent under the member ID the join returns, is
// not sent, and so can't move its new owner's committed offset. This is the
// member-ID guard.
//
// Under [ConsumerProtocol], franz-go keeps the member ID when the member is
// fenced, so the member-ID guard can't tell the sessions apart. franz-go
// reports the partitions as lost instead, and the Service commits nothing
// more for a lost partition. A commit already on its way is refused by
// Kafka, which checks the member's epoch.
//
// The Service logs, at INFO, the partitions it is assigned, has revoked and
// loses, with the topic and the partitions as attributes, through the
// LoggerProvider of the Setup's telemetry, under the scope
// github.com/z5labs/humus/queue/kafka. The records "partitions assigned",
// "partitions revoked" and "partitions lost" carry messaging.system,
// messaging.consumer.group.name, messaging.destination.name and
// humus.messaging.destination.partition.ids, the partitions they name. The
// WARN record "batch skipped: its commit was refused" carries the batch's
// partition as messaging.destination.partition.id, and its first and last
// offsets as humus.messaging.kafka.offset.first and
// humus.messaging.kafka.offset.last, beside messaging.system,
// messaging.consumer.group.name, messaging.destination.name and the
// refusal as error.type and exception.message.
//
// # Failures
//
// No panic is recovered: a panicking Processor crashes the process. Every
// other failure follows this table.
//
//	|                                  | AtLeastOnce                          | AtMostOnce                           |
//	|----------------------------------|--------------------------------------|--------------------------------------|
//	| Process returns an error         | not committed; the Service stops as  | already committed; logged at ERROR,  |
//	|                                  | on shutdown, and Serve returns the   | with the record's topic, partition   |
//	|                                  | error, naming the record; exit 1     | and offset; processing goes on       |
//	| Process panics                   | the process crashes; nothing after   | the process crashes; the batch was   |
//	|                                  | the last commit is committed         | committed                            |
//	| a commit fails because the       | not an error: franz-go rejoins the   | the same, and the batch whose commit |
//	| member was fenced out of the     | group; a later commit covers the     | failed is not processed: it is       |
//	| group or the group is            | records only while the partition     | logged at WARN with its offsets; if  |
//	| rebalancing                      | stays with the member, and           | the partition stays with the member, |
//	|                                  | otherwise its new owner processes    | the batch is lost                    |
//	|                                  | them again                           |                                      |
//	| any other commit fails           | the Service stops, and Serve returns | the same                             |
//	|                                  | the error; exit 1                    |                                      |
//	| a poll returns an error franz-go | the Service stops, and Serve returns | the same                             |
//	| doesn't retry, such as an        | the error; exit 1                    |                                      |
//	| authorization failure            |                                      |                                      |
//	| a broker refuses the SASL        | the Service stops, and Serve returns | the same                             |
//	| credentials                      | the error; exit 1                    |                                      |
//	| the brokers are unreachable      | franz-go keeps retrying, logs each   | the same                             |
//	|                                  | failed attempt at WARN, and kotel    |                                      |
//	|                                  | counts it; the Service keeps serving |                                      |
//
// A commit is refused for a fenced-out member with UNKNOWN_MEMBER_ID,
// ILLEGAL_GENERATION or FENCED_INSTANCE_ID, and during a rebalance with
// REBALANCE_IN_PROGRESS. Under the consumer protocol, it is also refused
// with STALE_MEMBER_EPOCH or FENCED_MEMBER_EPOCH, when the member's epoch is
// not the group's current one. A commit the Service doesn't send, because the
// partition isn't held under the member ID franz-go would send it under, is
// handled the same way. A poll's error ends the Service when it is an error
// code from Kafka that franz-go doesn't retry; an error code franz-go
// retries, or a failure to connect, is franz-go's to recover from.
//
// When the cluster answered with a Kafka error code, errors.As finds it in
// the error Serve returns as an [*Error], with the code's number, Kafka's
// name for it, such as TOPIC_AUTHORIZATION_FAILED, and whether the protocol
// marks it retriable. errors.Is(err, &kafka.Error{Code: 29}) matches any
// error with that code. A broker's refusal of the credentials is one too,
// such as SASL_AUTHENTICATION_FAILED. No error the Service returns has
// franz-go's types or values in it: any other error from the client keeps
// its message, and the standard library's errors it wraps, such as context,
// net and crypto/tls errors.
//
// An at-least-once failure stops the whole Service, not just its partition.
// The other partitions finish their record in flight and commit, so only
// the failed record and those after it are processed again, when the App
// restarts. An error that ends the Service is returned rather than logged,
// and the lifecycle logs it. Retries are the Processor's: a Processor that
// would rather skip a record that always fails than stop on it returns nil,
// after storing the record wherever it keeps dead letters.
//
// # Readiness
//
// A consumer is ready once it has joined its consumer group. [Service.Joined]
// returns a health.Monitor that is unhealthy until franz-go first hands the
// member an assignment, empty or not, and healthy from then until Serve
// returns. It goes in the readiness of whatever exposes the probes: a probes
// server, such as httphealth.NewService in a pod with no server of its own,
// or a health Service.
//
//	probes, err := httphealth.NewService(ctx, s, h, probeSettings, health.Readiness(consumer.Joined()))
//
// A rollout whose new pods can't reach the brokers then stalls, and is
// reported failed at its progress deadline, rather than replacing every old
// pod with pods that never consume. A member assigned no
// partition, because the group has more members than the topics have
// partitions, has joined, and is ready.
//
// A broker outage after the first join doesn't make a consumer unready. The
// outage hits every pod at once, so taking them all out of service would
// gain nothing, and franz-go rejoins the group on its own once the brokers
// are back. Neither does a rebalance, nor a fenced-out member rejoining.
//
// Joined is for readiness only. A liveness monitor would restart every pod
// in a broker outage, and the kubelet's restart backoff, up to five minutes
// by default, would then hold them down after the brokers return, while
// franz-go rejoins on its own. The errors a restart would fix, an error code
// franz-go doesn't retry and credentials a broker refuses, already end
// Serve, so the pod exits and is restarted without a probe.
//
// # Producing
//
// A [Producer] produces records to one Kafka cluster. The end user's Init
// builds it with [NewProducer], from [ProducerSettings], and any Service
// uses it: a Processor that writes to another topic or to a dead-letter
// topic, an HTTP handler that publishes an event, a job. It is not a
// Service. One Producer is safe for concurrent use, and serves every
// Service of the process:
//
//	dlq, err := kafka.NewProducer(s, h, ps) // ps is a kafka.ProducerSettings, sourced like Settings
//	if err != nil {
//		return nil, err
//	}
//	svc, err := kafka.NewService(s, h, settings, queue.ProcessorFunc[kafka.Message](func(ctx context.Context, m kafka.Message) error {
//		order, err := decode(m.Value)
//		if err != nil {
//			// A dead letter, stored before the record is committed.
//			return dlq.Produce(ctx, kafka.Record{Topic: "orders.dlq", Key: m.Key, Value: m.Value, Headers: m.Headers})
//		}
//		return store.Save(ctx, order)
//	}))
//
// ProducerSettings repeats Settings' Brokers, TLS and SASL, which mean what
// they mean there, take the same check and dial through the Network
// NewProducer is given the same way: a Producer may produce to a cluster other than the one a
// Service consumes, so each set is sourced on its own. NewProducer builds
// one franz-go client and opens no connection: the first call does.
//
// [Producer.Produce] is synchronous. It returns nil once the cluster has
// acknowledged every record, with acks from all in-sync replicas, or an
// error once one has failed. So a Processor that produces before it returns
// nil has the consumed record committed only after the produced one is
// stored. A caller that wants more throughput puts more records in one
// call, or calls from more goroutines: a call takes the same path through
// franz-go's buffers and batches as any other, and stops the linger on the
// partitions it produced to.
//
// Records outlive a cancelled call. Produce honours its context up to the
// moment it hands its records to franz-go: a call whose context is already
// done sends nothing, and returns an error that wraps the context's error.
// After the hand-off, a context that ends returns the call at once, with
// the same error, and its records stay in the client, until the cluster
// acknowledges them or DeliveryTimeout fails them. So a handler whose
// request is cancelled returns at once, and the grace period reaches a
// Process blocked in Produce. The records don't follow the caller's
// context, because franz-go can't cancel one caller's records on their
// own: it fails a batch by the context of its first record, fails every
// record buffered behind it on that partition, whoever produced them, and
// closes the broker's produce connection when it cancels a request in
// flight. One Producer serves the whole process, so a caller giving up
// would fail another caller's records. And a record already sent is
// stored whether the client still waits for it or not.
//
// DeliveryTimeout, 10s by default, bounds how long the cluster has to
// acknowledge the records of one call, franz-go's retries included. A
// record that isn't acknowledged by then fails, even one already sent, and
// may still have been stored, so a caller that produces it again may store
// it twice, which is at-least-once. Such a call returns at
// DeliveryTimeout, or a few milliseconds after, also while franz-go waits
// to retry a partition: a retriable error such as NOT_ENOUGH_REPLICAS
// makes franz-go wait for a metadata refresh, up to 5s, before it tries
// the partition again, so at the deadline the Producer has franz-go
// refresh at once, and franz-go fails the records at the try that follows.
// DeliveryTimeout is the one retry setting: how long a call lets franz-go
// keep trying. There is no retry count, no backoff and no retry budget,
// and no bedrock retry.Retrier around Produce, because franz-go retries,
// and a retry around it would do harm. franz-go's idempotent producer
// retries a batch on the sequence numbers that let the broker drop a batch
// it already stored, so a retry around Produce, handing the records over
// again under new sequence numbers, would store twice a record whose first
// send landed. franz-go retries a partition's batches in order, and a
// retry around Produce would send its records after whatever other calls
// produced in the meantime. And franz-go's retries don't multiply with
// callers: it retries a partition's batch, which holds every caller's
// records for that partition, once per backoff, so a thousand callers
// waiting on a dead partition cost one retry per backoff, not a thousand.
// Acks from all in-sync replicas and idempotence are franz-go's defaults,
// and not settings, and so are its partitioner, which hashes keyed records
// with murmur2 as Kafka's Java producer does, its linger, compression,
// batch size and buffer size.
//
// Records to one partition are stored in the order they are given: within
// one call, in the order of its records, and between calls on different
// goroutines, in the order they reach the client. When a record of a
// partition fails, franz-go fails the records buffered after it on that
// partition too, so a later record is never stored after an earlier one
// failed.
//
// When every record was acknowledged, Produce returns nil. Otherwise it
// returns one error joining each failed record's error, with its topic,
// and its partition when one was chosen. In a record's error, errors.As
// finds an [*Error] when the cluster answered with a Kafka error code, such
// as MESSAGE_TOO_LARGE, and errors.Is finds [ErrDeliveryTimeout], which
// matches context.DeadlineExceeded too, when the record wasn't acknowledged
// within DeliveryTimeout, whether its call's deadline or franz-go's own
// timeout failed it. A record failed because the Producer was closed is
// [ErrProducerClosed]. As for the Service, no error the Producer returns has
// franz-go's types or values in it. A failed call doesn't say which of its
// records were stored: the records that failed may have been stored
// anyway. Produce rejects a record with no Topic before it sends anything,
// and returns nil when given no records.
//
// A circuit breaker, bedrock's circuit.Breaker, guards the cluster, so
// that while the cluster keeps failing Produce fails at once rather than
// hold every caller for DeliveryTimeout: an HTTP handler that publishes an
// event answers 503 quickly during an outage, rather than after 10s. The
// first few calls wait, and the rest fail at once until a probe gets
// through. The dependency the breaker guards is the cluster: one Producer
// is one client to one cluster, with one breaker, which NewProducer builds
// from ProducerSettings' Breaker and BreakerPolicy. A process that produces
// to two clusters builds two Producers.
//
// Each call to Produce is one call through the breaker. It is admitted
// once each record's span has started and its headers carry the trace
// context, and before any record reaches franz-go, and it is counted once
// every record has its result, which may be after Produce returns. While
// the breaker is open, Produce returns an error wrapping a
// *circuit.RejectedError, which matches circuit.ErrRejected and says how
// much longer the breaker stays open, at once and with nothing sent. Each
// record's span records the rejection as a failure, and neither messaging
// instrument counts the record, which was never sent; humus.circuit.calls
// counts the call, once, as rejected. Produce doesn't retry a
// rejected call: whether to wait and try again is the caller's, as queue's
// contract leaves retries to the Processor. A call whose context is already
// done, and a call after the cluster refused the credentials, return before
// the breaker, so it counts neither.
//
// The breaker counts the cluster, not the records or the callers. It sees
// each call's result with the call's own context, which a caller giving up
// doesn't cancel, so a caller giving up never counts:
//
//   - a success is a call whose every record was acknowledged;
//   - a call is ignored, and counts as nothing, when its records failed for
//     their own reasons or their topics', not the cluster's: a Kafka error
//     code franz-go doesn't retry, such as MESSAGE_TOO_LARGE, INVALID_RECORD
//     or TOPIC_AUTHORIZATION_FAILED, or UNKNOWN_TOPIC_OR_PARTITION once
//     franz-go has given up on the topic. One topic's mistake doesn't open
//     the breaker for the others;
//   - a failure is anything else, the cluster not storing records in time:
//     DeliveryTimeout passing, which a record's error says with
//     [ErrDeliveryTimeout], a retriable error code franz-go stopped on, or a
//     connection that failed.
//
// One breaker covers every partition. When one broker of three is down,
// the calls to the partitions it leads fail and the rest succeed, which the
// default policy may or may not trip on. A breaker per broker or per
// partition would follow Kafka's failures more closely, but franz-go picks
// a record's partition inside the client, after the breaker has admitted
// the call. franz-go moves unkeyed records away from backed-up partitions,
// and a keyed record has only one partition.
//
// When a broker refuses the Producer's SASL credentials, with
// SASL_AUTHENTICATION_FAILED, UNSUPPORTED_SASL_MECHANISM or
// ILLEGAL_SASL_STATE, the Producer fails every call, since it can't stop
// the App as the Service does. franz-go would otherwise retry the
// connection, and each call would wait out its DeliveryTimeout with no sign
// of why. On the first refusal the Producer emits one ERROR record, under
// the scope github.com/z5labs/humus/queue/kafka, with messaging.system,
// server.address and server.port naming the broker, and the calls waiting
// on their records return the refusal. From then on every Produce returns
// it at once, with nothing sent. The error names the broker as host:port,
// as the Service's does, and errors.As finds its [*Error] in it, such as
// SASL_AUTHENTICATION_FAILED. Credentials don't fix themselves while the
// process runs, so the Producer never tries them again: a Processor that
// produces fails its record, and under queue.AtLeastOnce the Service stops
// and the App is restarted with whatever the secret holds then.
//
// The Producer is not a Service, so the lifecycle doesn't stop it: the
// Services that use it stop first. NewProducer registers one function with
// the Setup's OnStop, which runs once every Service has returned. It
// flushes the client with the grace period's context, which waits for the
// records still in it, such as those of a call that returned when its
// context was done, and then closes the client. Then it waits, with the
// same context, until the breaker has counted every call it admitted, and
// until kotel's produce counters have counted every record the cluster
// acknowledged, so the telemetry SDK's last collection has them. It
// returns once every call it admitted has been counted, not only once the
// client holds no records: franz-go hands a record its result before
// Flush sees it gone, and the breaker counts the call after that, so
// without the wait a call's circuit breaker record and its
// humus.circuit.calls and humus.circuit.transitions counts could come after
// the telemetry SDK's Shutdown and be lost. That holds for a call that
// returned the credentials' refusal, one whose context was done after its
// records were handed to the client, and one whose caller is still
// waiting. When the grace period runs out first, closing the client fails
// what is left with [ErrProducerClosed], and those records are lost. The
// function still waits for each of them to have its send span, with
// [ErrProducerClosed]'s error.type and an error status, and its counts in
// messaging.client.sent.messages and messaging.client.operation.duration,
// so the telemetry SDK's last collection shows which records the shutdown
// lost, and why. franz-go hands a closed client's records their results on
// a goroutine nothing waits for, which can run after Close has returned.
// That wait isn't bounded by the grace period, which is over, and needs no
// bound: a closed client fails every record at once, without waiting on
// the cluster. A call that hands its records to the client only after
// that wait, such as one still in a fault's Delay, isn't waited for. The
// breaker may not count those records' calls, kotel's counters may miss
// records franz-go had yet to report to it, and the function returns an
// error that wraps the context's error, which the lifecycle reports as a
// *humus.GracePeriodError. A Produce after that, from a goroutine the end
// user left running, fails at once with an error that wraps
// [ErrProducerClosed]. If the end user's Init fails after NewProducer, the
// lifecycle runs the function too, so the client is closed and none of
// franz-go's goroutines outlive the App.
//
// The Producer's client logs through the Setup's LoggerProvider, under the
// scope github.com/twmb/franz-go/pkg/kgo, as the Service's does.
//
// Each change of the breaker's state is one log record of the Producer's,
// under the scope github.com/z5labs/humus/queue/kafka, in the context of
// the call that made it: circuit breaker open at WARN, and circuit breaker
// half-open and circuit breaker closed at INFO. Its attributes are the
// cluster's: messaging.system, set to kafka, and server.address and
// server.port of the first of ProducerSettings.Brokers, the seed the end
// user named first rather than the broker that answered. Then come
// humus.circuit.previous_state, the state the breaker left, and the counts
// of that state: humus.circuit.successes, humus.circuit.failures,
// humus.circuit.consecutive_successes, humus.circuit.consecutive_failures
// and humus.circuit.timed_out. The bodies and the attributes are those of
// humus's other clients, so one query finds every breaker.
//
// The breaker is measured too, with three instruments of humus's own, from
// the Setup's MeterProvider, under the scope
// github.com/z5labs/humus/queue/kafka. Every data point carries the
// cluster's attributes, messaging.system, server.address and server.port,
// the same as the breaker's log records, and nothing per call, such as
// messaging.destination.name. Every other attribute's value is the String()
// of bedrock's own type:
//
//   - humus.circuit.state, an asynchronous UpDownCounter in {breaker}, with
//     humus.circuit.state: closed, open or half-open, a circuit.State. At
//     each collection it reads the breaker's state once and observes 1 for
//     it and 0 for the other two, so it reads half-open as soon as
//     Breaker.OpenFor has passed, with no call made. Two Producers for two
//     clusters are two series, told apart by their first brokers. It is
//     still read by the App's last collection, after the OnStop functions,
//     so the final export has the state the App stopped in.
//   - humus.circuit.transitions, a Counter in {transition}, with
//     humus.circuit.state, the state the breaker went to, and
//     humus.circuit.previous_state, the state it left: one for each change
//     of state, beside its log record. It catches a breaker that opens and
//     closes between two collections.
//   - humus.circuit.calls, a Counter in {call}, with humus.circuit.outcome:
//     success, failure or ignored, a circuit.Outcome, as each call counted
//     in the breaker; or rejected, for a call the breaker didn't admit. One
//     call is one Produce, whatever its number of records, and it is counted
//     once every record has its result, which may be after Produce returns.
//     A call the breaker never saw, one whose context was already done or
//     one after the cluster refused the credentials, counts nothing.
//
// The Producer records no humus.retry.decisions, as humus's HTTP and gRPC
// clients do: franz-go retries inside a produce request, and exposes no
// decision to count. A View in the end user's telemetry Builder drops or
// renames any of the three. humus has no setting to turn them off.
//
// # Failure injection
//
// Both halves of the package take part in failure injection with the
// fault.Injector in the Setup's Faults, which the App builds from
// humus.WithFaults. Without humus.WithFaults, nothing is evaluated or
// stripped: a scenario in a record's baggage goes through like any other
// member, and TrustScenario is never asked.
//
// A Producer is an injection point per topic, kafka:<topic>, such as
// kafka:orders. A request or job whose context carries a failure scenario
// can then make its produce calls to one topic fail or slow down, and the
// end user sees how the whole service copes, its breaker included. Each
// record of a call the breaker admits evaluates its topic's point once,
// with its own context, just after the breaker admits the call, so its
// humus.fit.evaluation event goes on the record's send span. A call the
// breaker rejects evaluates nothing.
//
// A call is one unit, as the breaker counts it:
//
//   - an abort: when any record's fault aborts, every record of the call
//     fails unsent, with that point's *fault.InjectedError, which matches
//     fit.ErrInjected. The first aborting record, in the call's order,
//     names the point. Produce returns an error joining each record's, with
//     its topic. Each record's span records the error, with error.type
//     github.com/z5labs/humus/fault.InjectedError, and neither messaging
//     instrument counts the call, as for a call the breaker rejected;
//   - a delay: the call waits the longest Delay of its records, and then
//     goes on as usual, with what is left of DeliveryTimeout. The wait is
//     inside DeliveryTimeout, so a Delay it cuts short fails the call
//     unsent, with a *fault.InjectedError whose Err is the timeout's
//     cause, which matches context.DeadlineExceeded and not
//     fit.ErrInjected. A caller whose context ends during the wait
//     returns at once, as it does while the cluster is slow, and the call's
//     records go on after the wait, as records handed to franz-go do.
//
// A fault is a real failure: the breaker's classifier, unchanged, decides a
// call an abort or a cut-short delay ended a Failure, since no record
// failed for its own reason. So a scenario that aborts kafka:orders opens
// the breaker under the default policy, as a cluster that is down does,
// and the breaker then rejects every call, with a scenario or not, until a
// probe gets through. humus.circuit.calls counts these calls like any
// other.
//
// The Producer strips the scenario from the context each record's headers
// are injected from, unless ProducerSettings.ForwardScenario is set: the
// consumers of a topic the end user hasn't decided about are a trust
// boundary. Every other baggage member goes, and the record's own context,
// which its point is evaluated with, keeps the scenario. Each strip adds a
// humus.fit.strip event, with no attributes, to the record's span. Set
// ForwardScenario for a topic whose consumers take part in failure
// injection with the same codec, such as another service of the end
// user's, so that a scenario can reach the points they produce to in turn.
//
// A Service strips the scenario a record carries from producers the end
// user hasn't chosen to trust, after the record's process span starts and
// before Process sees it, so a producer the end user doesn't control can't
// make the consumer fail on purpose. A record it doesn't trust reaches
// Process with the scenario stripped from its context, and every other
// baggage member kept, and its span gets a humus.fit.strip event, with no
// attributes. Settings.TrustScenario decides which records are trusted. It
// is given the Message, scenario and all, and asked only about a record
// that carries a scenario, so it costs nothing on any other record. When
// it is nil, the default, no producer is trusted, and every scenario is
// stripped. A panic in it is not recovered, as a panic in a Processor
// isn't.
//
// Who can produce to a topic is the cluster's to decide, with its ACLs, so
// trusting a record by its topic trusts every producer the ACLs let in.
// For example, a Service that consumes a topic only the end user's own
// services can write to trusts its records:
//
//	settings.TrustScenario = func(m kafka.Message) bool {
//		return m.Topic == "orders"
//	}
//
// TrustScenario and ForwardScenario are set in code, not sourced: who is
// trusted is the end user's design decision, not an operator's.
//
// # Telemetry
//
// The Service and the Producer report through the Setup's telemetry and
// never through OpenTelemetry's globals: their tracers and meters come from
// the SDK's TracerProvider and MeterProvider, under the scope
// github.com/z5labs/humus/queue/kafka, and their propagator is the SDK's
// Propagator.
//
// Each record is processed under a span of its own, named "process
// <topic>", of kind CONSUMER, whose context Process is given. The span's
// parent is the trace context the propagator extracts from the record's
// headers, so a producer's trace continues through the consumer, and the
// producer's baggage, and only the producer's, is on Process's context too,
// less a failure scenario the Service strips (see Failure injection).
// A record whose headers carry no trace context starts a new trace. Under
// queue.AtMostOnce, the ERROR record of a failed record carries its span's
// context. The span's attributes are
// messaging.system (kafka), messaging.operation.type and
// messaging.operation.name (both process), messaging.destination.name,
// messaging.destination.partition.id, messaging.consumer.group.name and
// messaging.kafka.offset. The record's key is not recorded. When Process
// returns an error, under either Delivery, the error is recorded on the
// span as an exception event, with error.type and an error status.
//
// The Service records three instruments of OpenTelemetry's messaging
// conventions, as semconv v1.43.0 names them:
//
//   - messaging.client.consumed.messages counts the records handed to the
//     Processor, with messaging.operation.name set to process;
//   - messaging.process.duration is how long each Process took, in seconds,
//     with messaging.operation.name set to process, and error.type when it
//     failed;
//   - messaging.client.operation.duration is how long each commit took, in
//     seconds, with messaging.operation.name set to commit and
//     messaging.operation.type to settle, and error.type when it failed.
//
// Each also has messaging.system, messaging.consumer.group.name,
// messaging.destination.name and messaging.destination.partition.id.
//
// The Producer sends each record it hands to franz-go under a span of its
// own, named "send <topic>", of kind PRODUCER, a child of the span in
// Produce's context. The span's attributes are messaging.system (kafka),
// messaging.operation.type and messaging.operation.name (both send) and
// messaging.destination.name, and, once the record is acknowledged,
// messaging.destination.partition.id and messaging.kafka.offset. The
// record's key is not recorded. The span ends when the record is
// acknowledged or fails, as its result arrives, which may be after Produce
// returns. A failure is recorded on it as an exception event, with
// error.type and an error status. The Producer's OnStop function waits for
// the span of every record the client held to end, the records the grace
// period cut short among them, so the telemetry SDK's Shutdown collects
// it.
//
// The span's context goes into the record's headers. Before injecting, the
// Producer removes every header of the record whose key is one of the
// propagator's fields, such as a dead letter's copy of the consumed
// record's traceparent. The propagator then injects the span's context and
// the baggage of Produce's context, less a failure scenario the Producer
// strips (see Failure injection); with the default propagator, those are
// traceparent, tracestate and baggage. So the process span of a Service
// that consumes the record, on any topic, is a child of its send span, and
// inside a Process, the send span is a child of the process span: one trace
// runs from the first producer through every topic a record passes
// through.
//
// The Producer records two more instruments of the messaging conventions:
//
//   - messaging.client.sent.messages counts each record once its result is
//     known, with messaging.operation.name set to send, and error.type when
//     it failed;
//   - messaging.client.operation.duration is how long each record took,
//     from Produce taking it to its result, in seconds, with
//     messaging.operation.name and messaging.operation.type set to send,
//     and error.type when it failed.
//
// Each also has messaging.system, messaging.destination.name and, once
// franz-go has chosen it, messaging.destination.partition.id. A record
// Produce rejected for having no topic, and the records of a call whose
// context was already done, were never sent: they start no span, and
// neither instrument counts them.
//
// franz-go's broker metrics come from the Meter of franz-go's kotel plugin,
// which the Service and the Producer each build with the Setup's
// MeterProvider and nothing else, and hand their client as hooks. Its
// instruments are kotel's, under kotel's own scope,
// github.com/twmb/franz-go/plugin/kotel, with names such as
// messaging.kafka.connects.count, messaging.kafka.connect_errors.count and
// messaging.kafka.fetch_records.count. By broker, with a node_id attribute,
// they count the connections opened, the connection errors and the
// connections closed, the bytes read and written, and the read and write
// errors. By broker and topic, with node_id and topic, they count the
// records and the bytes fetched, and, for the Producer, the records and
// the bytes produced, in messaging.kafka.produce_records.count and
// messaging.kafka.produce_bytes.count. kotel's tracer is not used.
//
// The Producer's produce counters count every record the cluster
// acknowledged, the last ones before the App exits among them, such as a
// job's that produces and returns, or a dead letter a Processor produces
// during the shutdown. franz-go reports a written batch to kotel from a
// goroutine nothing waits for, which can run after the records' calls have
// returned, so the Producer's OnStop function waits, within the grace
// period, until kotel has counted every acknowledged record, and the
// telemetry SDK's Shutdown, which comes after it, collects them.
//
// humus renames neither set of instruments. Their names are semconv's and
// kotel's, at the versions this module pins, so a change to the names of
// either, through a semconv or a kotel upgrade, is a breaking change to
// this package.
//
// Against kfake, franz-go's fake cluster, a clean shutdown counts one read
// error for the broker, during the shutdown and never before it. An alert on
// messaging.kafka.read_errors.count should allow for it.
//
// franz-go's own logs go through the same LoggerProvider, under the scope
// github.com/twmb/franz-go/pkg/kgo, and never to standard error or the log
// package's default logger. They include a broker it can't reach, which it
// logs on every attempt while it retries, a rebalance and a retried
// request. Each of franz-go's messages is one record: the message is its
// body, and franz-go's key-value pairs are its attributes, where a string,
// a number or a bool keeps its type, an error is its text, and any other
// value is its fmt text. franz-go's levels are its severities: error is
// ERROR, warn is WARN, info is INFO and debug is DEBUG.
//
// The Service asks the Logger of that scope which severities it is enabled
// for, and franz-go builds no message below the lowest of them. A
// LoggerProvider with no severity filter is enabled for every severity, so
// with one franz-go logs at DEBUG: a record for every request it writes and
// every response it reads. The end user's Builder quiets franz-go as it does
// any scope: with a
// LoggerProvider whose Logger for github.com/twmb/franz-go/pkg/kgo is
// enabled only from, say, WARN, franz-go logs nothing at INFO or DEBUG, and
// with one enabled for nothing, franz-go logs nothing at all.
//
// # Settings
//
// [Settings] holds what configures a consumer: the brokers, the consumer
// group and the topics, how records are delivered, how the brokers are
// dialled and authenticated, the group's timeouts and fetch bounds, the
// partition assignment strategies the Service offers the group, and the
// group protocol it joins with.
// Every field is a plain value, [DefaultSettings] gives the package's
// defaults, and each checked field has a check that reports what is wrong
// with a value without naming the field. The package reads no environment
// variable and no file: the end user sources the settings in their Init,
// with whatever variable names they choose, and runs each field's check as
// they do:
//
//	d := kafka.DefaultSettings()
//	settings, err := config.Struct(func(r *config.Resolver) kafka.Settings {
//		k := d
//		// No .Default: Brokers, GroupID and Topics are required, so an unset variable fails as not found.
//		k.Brokers = r.Get(env("KAFKA_BROKERS").Map(list).Validate(kafka.CheckBrokers))
//		k.GroupID = r.Get(env("KAFKA_GROUP_ID").Validate(kafka.CheckGroupID))
//		k.Topics = r.Get(env("KAFKA_TOPICS").Map(list).Validate(kafka.CheckTopics))
//		k.SessionTimeout = r.Get(env("KAFKA_SESSION_TIMEOUT").Parse(time.ParseDuration).Default(d.SessionTimeout).Validate(kafka.CheckSessionTimeout))
//		return k
//	}).Read(ctx)
//
// Here env and list are the end user's own helpers: env names a variable,
// and list splits a comma-separated value. A variable that isn't set fails
// as not found, and a value that fails its check fails Init, naming the
// variable, so the process exits 78.
//
// Brokers, GroupID and Topics have no default, so the end user always
// sources them, with no .Default in their chains. DefaultSettings leaves
// them nil and "", which their checks reject.
//
// Delivery is the end user's design decision rather than an operator's:
// whether a record may be processed twice or lost is a property of the
// Processor, not of a deployment. So most Inits set it in code, and
// DefaultSettings gives the safe one, [queue.AtLeastOnce]. It is checked
// with [queue.CheckDelivery].
//
// TLS and SASL have no check, and nil turns each off: plaintext, and no
// authentication. TLS covers mTLS: the client certificate goes in the
// config's Certificates. For SASL the end user picks one of the package's
// mechanisms, [Plain], [ScramSHA256], [ScramSHA512], [OAuthBearer] or
// [AWSMSKIAM], and supplies its credentials from wherever they keep them.
// An end user who needs another mechanism, or SASL's authorization ID,
// implements [SASLMechanism].
//
// Assignors defaults to []Assignor{CooperativeStickyAssignor}, franz-go's
// default, so a rebalance revokes only the partitions that move. A group
// whose other members offer only eager assignors, or a rolling switch
// between strategies, lists more than one, as [Revocation and loss]
// describes. It is checked with [CheckAssignors].
//
// GroupProtocol defaults to [ClassicProtocol], in which a member of the
// group assigns the partitions. Under [ConsumerProtocol], KIP-848's
// protocol, the brokers assign them, with the server assignor the first of
// Assignors picks: range for [RangeAssignor], uniform for [StickyAssignor]
// and [CooperativeStickyAssignor]. [NewService] rejects ConsumerProtocol when
// the first is [RoundRobinAssignor], which has no server assignor. The
// consumer protocol needs Kafka 4.0 or later, 4.3 or later is recommended,
// and older brokers are joined with the classic protocol. It is checked
// with [CheckGroupProtocol].
//
// SessionTimeout and FetchMaxBytes keep franz-go's defaults, 45s and 50 MiB.
// RebalanceTimeout is 60s, franz-go's default, because a revoked
// partition's record in flight has to finish within it before the
// partition moves to another member. MaxPollRecords, 500, bounds how many
// records one poll hands out, which bounds how many records an
// at-most-once poll can lose, and how long a revoke waits for the records
// in flight.
package kafka
