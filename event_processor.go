package ldevents

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/launchdarkly/go-jsonstream/v3/jwriter"
	"github.com/launchdarkly/go-sdk-common/v3/ldcontext"
	"github.com/launchdarkly/go-sdk-common/v3/ldlog"
	"github.com/launchdarkly/go-sdk-common/v3/ldsampling"
	"github.com/launchdarkly/go-sdk-common/v3/ldtime"
	"github.com/launchdarkly/go-sdk-common/v3/ldvalue"
)

// anyEventInput and anyEventOutput only exist to make it a little clearer in the code whether we're referring
// to something in the inbox or the outbox.
type anyEventInput interface{}
type anyEventOutput interface{}

type defaultEventProcessor struct {
	inboxCh       chan eventDispatcherMessage
	inboxFullOnce sync.Once
	closeOnce     sync.Once
	loggers       ldlog.Loggers
	eventMetrics  EventMetrics
}

type eventDispatcher struct {
	config                  EventsConfiguration
	outbox                  *eventsOutbox
	flushCh                 chan *flushPayload
	senderResultCh          chan senderResult
	workersGroup            *sync.WaitGroup
	userKeys                lruCache
	lastKnownPastTime       ldtime.UnixMillisecondTime
	deduplicatedContexts    int
	eventsInLastBatch       int
	cooldown                *deliveryCooldownTracker
	warnedDiscardThisWindow bool // limits the in-window discard warning to once per cooldown window
	currentTimestampFn      func() ldtime.UnixMillisecondTime
	sampler                 *ldsampling.RatioSampler
}

type flushPayload struct {
	diagnosticEvent ldvalue.Value
	events          []anyEventOutput
	summary         eventSummary
	completed       chan struct{}
	token           windowToken
}

// senderResult carries a delivery outcome from a flush worker back to the dispatcher, along with
// the window token the delivery was dispatched under.
type senderResult struct {
	result EventSenderResult
	token  windowToken
}

// Payload of the inboxCh channel.
type eventDispatcherMessage interface{}

type sendEventMessage struct {
	event anyEventInput
}

type flushEventsMessage struct {
	replyCh chan struct{}
}

type shutdownEventsMessage struct {
	replyCh chan struct{}
}

type syncEventsMessage struct {
	replyCh chan struct{}
}

const (
	maxFlushWorkers = 5
)

// NewDefaultEventProcessor creates an instance of the default implementation of analytics event processing.
func NewDefaultEventProcessor(config EventsConfiguration) EventProcessor {
	if config.EventMetrics == nil {
		config.EventMetrics = NoOpEventMetrics{}
	}
	inboxCh := make(chan eventDispatcherMessage, config.Capacity)
	startEventDispatcher(config, inboxCh)
	return &defaultEventProcessor{
		inboxCh:      inboxCh,
		loggers:      config.Loggers,
		eventMetrics: config.EventMetrics,
	}
}

func (ep *defaultEventProcessor) RecordEvaluation(ed EvaluationData) {
	ep.postNonBlockingMessageToInbox(sendEventMessage{event: ed})
}

func (ep *defaultEventProcessor) RecordIdentifyEvent(e IdentifyEventData) {
	ep.postNonBlockingMessageToInbox(sendEventMessage{event: e})
}

func (ep *defaultEventProcessor) RecordCustomEvent(e CustomEventData) {
	ep.postNonBlockingMessageToInbox(sendEventMessage{event: e})
}

func (ep *defaultEventProcessor) RecordMigrationOpEvent(e MigrationOpEventData) {
	ep.postNonBlockingMessageToInbox(sendEventMessage{event: e})
}

func (ep *defaultEventProcessor) RecordRawEvent(data json.RawMessage) {
	ep.postNonBlockingMessageToInbox(sendEventMessage{event: rawEvent{data: data}})
}

func (ep *defaultEventProcessor) Flush() {
	ep.postNonBlockingMessageToInbox(flushEventsMessage{})
}

func (ep *defaultEventProcessor) FlushBlocking(timeout time.Duration) bool {
	replyCh := make(chan struct{}, 1)
	m := flushEventsMessage{replyCh: replyCh}
	ep.inboxCh <- m
	var deadline <-chan time.Time
	if timeout > 0 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		deadline = timer.C
	}
	select {
	case <-m.replyCh:
		return true
	case <-deadline:
		return false
	}
}

func (ep *defaultEventProcessor) postNonBlockingMessageToInbox(e eventDispatcherMessage) {
	select {
	case ep.inboxCh <- e:
		return
	default: // COVERAGE: no way to simulate this condition in unit tests
	}
	// If the inbox is full, it means the eventDispatcher is seriously backed up with not-yet-processed events.
	// This is unlikely, but if it happens, it means the application is probably doing a ton of flag evaluations
	// across many goroutines-- so if we wait for a space in the inbox, we risk a very serious slowdown of the
	// app. To avoid that, we'll just drop the event. The log warning about this will only be shown once.
	ep.inboxFullOnce.Do(func() { // COVERAGE: no way to simulate this condition in unit tests
		ep.loggers.Warn("Events are being produced faster than they can be processed; some events will be dropped")
	})
	if _, ok := e.(sendEventMessage); ok {
		ep.eventMetrics.RecordDroppedEvents(1)
	}
}

func (ep *defaultEventProcessor) Close() error {
	ep.closeOnce.Do(func() {
		// We put the flush and shutdown messages directly into the channel instead of calling
		// postNonBlockingMessageToInbox, because we *do* want to block to make sure there is room in the channel;
		// these aren't analytics events, they are messages that are necessary for an orderly shutdown.
		ep.inboxCh <- flushEventsMessage{}
		m := shutdownEventsMessage{replyCh: make(chan struct{})}
		ep.inboxCh <- m
		<-m.replyCh
	})
	return nil
}

func startEventDispatcher(
	config EventsConfiguration,
	inboxCh <-chan eventDispatcherMessage,
) {
	ed := &eventDispatcher{
		config:             config,
		outbox:             newEventsOutbox(config.Capacity, config.Loggers, config.EventMetrics),
		flushCh:            make(chan *flushPayload, 1),
		senderResultCh:     make(chan senderResult, maxFlushWorkers),
		workersGroup:       &sync.WaitGroup{},
		userKeys:           newLruCache(config.UserKeysCapacity),
		cooldown:           newDeliveryCooldownTracker(config.timeNowFn),
		currentTimestampFn: config.currentTimeProvider,
		sampler:            ldsampling.NewSampler(),
	}

	if ed.currentTimestampFn == nil {
		ed.currentTimestampFn = ldtime.UnixMillisNow
	}

	formatter := &eventOutputFormatter{
		contextFormatter: newEventContextFormatter(config),
		config:           config,
	}

	ctx, workerCancelFunc := context.WithCancel(context.Background())

	// Start a fixed-size pool of workers that wait on flushTriggerCh. This is the
	// maximum number of flushes we can do concurrently.
	for i := 0; i < maxFlushWorkers; i++ {
		go runFlushTask(ctx, config, formatter, ed.flushCh, ed.workersGroup, ed.senderResultCh)
	}
	if config.DiagnosticsManager != nil {
		event := config.DiagnosticsManager.CreateInitEvent()
		ed.sendDiagnosticsEvent(event)
	}
	go ed.runMainLoop(inboxCh, workerCancelFunc)
}

func (ed *eventDispatcher) runMainLoop(
	inboxCh <-chan eventDispatcherMessage,
	workerCancelFunc context.CancelFunc,
) {
	if err := recover(); err != nil { // COVERAGE: no way to simulate this condition in unit tests
		ed.config.Loggers.Errorf("Unexpected panic in event processing thread: %+v", err)
	}

	flushInterval := ed.config.FlushInterval
	if flushInterval <= 0 { // COVERAGE: no way to test this logic in unit tests
		flushInterval = DefaultFlushInterval
	}
	userKeysFlushInterval := ed.config.UserKeysFlushInterval
	if userKeysFlushInterval <= 0 { // COVERAGE: no way to test this logic in unit tests
		userKeysFlushInterval = DefaultUserKeysFlushInterval
	}
	flushTicker := time.NewTicker(flushInterval)
	usersResetTicker := time.NewTicker(userKeysFlushInterval)

	var diagnosticsTicker *time.Ticker
	var diagnosticsTickerCh <-chan time.Time
	diagnosticsManager := ed.config.DiagnosticsManager
	if diagnosticsManager != nil {
		interval := ed.config.DiagnosticRecordingInterval
		if interval > 0 {
			if interval < MinimumDiagnosticRecordingInterval { // COVERAGE: no way to test this logic in unit tests
				interval = DefaultDiagnosticRecordingInterval
			}
		} else {
			if ed.config.forceDiagnosticRecordingInterval > 0 {
				interval = ed.config.forceDiagnosticRecordingInterval
			} else {
				interval = DefaultDiagnosticRecordingInterval
			}
		}
		diagnosticsTicker = time.NewTicker(interval)
		diagnosticsTickerCh = diagnosticsTicker.C
	}

	for {
		// Drain the sender-result channel with a higher priority than anything else, so that the
		// delivery cooldown state is current before any later message or flush tick is processed.
		// (A flush request that was already queued behind a window-opening failure is therefore
		// processed in-window and discarded.)
		select {
		case result, ok := <-ed.senderResultCh:
			if !ok { // COVERAGE: defensive; the channel is only closed on the shutdown path, which returns
				return
			}
			ed.handleSenderResult(result)
			continue
		default:
		}
		select {
		case message := <-inboxCh:
			switch m := message.(type) {
			case sendEventMessage:
				ed.processEvent(m.event)
			case flushEventsMessage:
				ed.triggerFlush(m.replyCh)
			case syncEventsMessage:
				ed.workersGroup.Wait()
				m.replyCh <- struct{}{}
			case shutdownEventsMessage:
				flushTicker.Stop()
				usersResetTicker.Stop()
				if diagnosticsTicker != nil {
					diagnosticsTicker.Stop()
				}
				close(ed.flushCh)      // Causes all idle flush workers to terminate
				workerCancelFunc()     // Causes all in-progress workers to abandon their work and exit.
				ed.workersGroup.Wait() // Wait to make sure all the workers have fully completed their work.

				close(ed.senderResultCh)
				m.replyCh <- struct{}{}
				return
			}
		case result, ok := <-ed.senderResultCh:
			if !ok { // COVERAGE: defensive; the channel is only closed on the shutdown path, which returns
				return
			}
			ed.handleSenderResult(result)
		case <-flushTicker.C:
			ed.triggerFlush(nil)
		case <-usersResetTicker.C:
			ed.userKeys.clear()
		case <-diagnosticsTickerCh:
			if diagnosticsManager == nil || !diagnosticsManager.CanSendStatsEvent() {
				// COVERAGE: no way to test this logic in unit tests
				break
			}
			event := diagnosticsManager.CreateStatsEventAndReset(
				ed.outbox.droppedEvents,
				ed.deduplicatedContexts,
				ed.eventsInLastBatch,
			)
			ed.outbox.droppedEvents = 0
			ed.deduplicatedContexts = 0
			ed.eventsInLastBatch = 0
			ed.sendDiagnosticsEvent(event)
		}
	}
}

// handleSenderResult updates server-time calibration and the delivery cooldown state from the
// outcome of an analytics payload delivery. (Flush workers do not publish results for diagnostic
// payloads, so diagnostic deliveries never affect cooldown state.)
func (ed *eventDispatcher) handleSenderResult(sr senderResult) {
	result := sr.result
	if result.TimeFromServer > 0 && !result.IsUnexpectedFailure() {
		ed.lastKnownPastTime = result.TimeFromServer
	}
	switch {
	case result.IsUnexpectedFailure():
		if window, opened := ed.cooldown.recordUnexpectedFailure(sr.token); opened {
			ed.warnedDiscardThisWindow = false
			// When the cooldown window opens, any index or identify events in the refused batch were
			// lost with it: forget all context keys so later payloads carry the full contexts again.
			ed.userKeys.clear()
			ed.config.Loggers.Errorf(
				"Event delivery failed with an unexpected error (HTTP status %d);"+
					" event delivery will not be attempted for the next %s",
				result.StatusCode, window.Round(time.Second))
		}
	case result.Success:
		if resumed := ed.cooldown.recordSuccess(sr.token); resumed {
			ed.config.Loggers.Info("Event delivery resumed after cooldown")
		}
	default:
		ed.cooldown.recordFailure(sr.token)
	}
}

func (ed *eventDispatcher) processEvent(evt anyEventInput) {
	var samplingRatio ldvalue.OptionalInt

	// Decide whether to add the event to the payload. Feature events may be added twice, once for
	// the event (if tracked) and once for debugging.
	willAddFullEvent := true
	var debugEvent anyEventInput
	var eventContext EventInputContext
	var creationDate ldtime.UnixMillisecondTime
	switch evt := evt.(type) {
	case EvaluationData:
		samplingRatio = evt.SamplingRatio
		if evt.ForceSampling {
			samplingRatio = ldvalue.NewOptionalInt(1)
		}

		eventContext = evt.Context
		creationDate = evt.CreationDate

		// add all feature events to summaries, provided we aren't specifically
		// excluding them.
		if !evt.ExcludeFromSummaries {
			ed.outbox.addToSummary(evt)
		}

		// An override-affected evaluation appears only in the summary counters. It produces no
		// individual feature event and no debug event, regardless of the flag's configuration.
		willAddFullEvent = evt.RequireFullEvent && !evt.OverrideAffected
		if !evt.OverrideAffected && ed.shouldDebugEvent(&evt) {
			de := evt
			de.debug = true
			debugEvent = de
		}
	case IdentifyEventData:
		samplingRatio = evt.SamplingRatio
		if evt.ForceSampling {
			samplingRatio = ldvalue.NewOptionalInt(1)
		}

		eventContext = ed.contextForIndexOrIdentify(evt.Context)
		if eventContext.preserialized == nil && eventContext.context.Err() != nil {
			// The input context would have likely been valid, but after filtering it is not.
			// As this is an identify event there is nothing to add to the outbox and we should return.
			return
		}
		evt.Context = eventContext
		ed.outbox.addEvent(evt)
		_ = ed.userKeys.add(eventContext.context.FullyQualifiedKey())
		// We add the key to the cache to indicate it was seen, and no additional
		// events would be sent.
		return
	case CustomEventData:
		samplingRatio = evt.SamplingRatio
		if evt.ForceSampling {
			samplingRatio = ldvalue.NewOptionalInt(1)
		}

		eventContext = evt.Context
		creationDate = evt.CreationDate
	case MigrationOpEventData:
		samplingRatio = evt.SamplingRatio
		if evt.ForceSampling {
			samplingRatio = ldvalue.NewOptionalInt(1)
		}

		if ed.shouldSample(samplingRatio) {
			ed.outbox.addEvent(evt)
		}
		// We can halt execution here as a migration event shouldn't generate an index or debug event.
		return
	default:
		ed.outbox.addEvent(evt)
		return
	}
	// For each context we haven't seen before, we add an index event before the event that referenced
	// the context - unless the original event will contain an inline context (e.g. an identify event).
	// Anonymous contexts are omitted before the lookup, so the cache holds the same key an identify
	// event records, and a context with nothing left to index is skipped. Most events find their key
	// in the cache, so the filtered context is built only on a cache miss.
	if key, ok := ed.indexKey(eventContext); ok {
		if ed.userKeys.add(key) {
			ed.deduplicatedContexts++
		} else {
			ed.outbox.addEvent(indexEvent{
				BaseEvent{CreationDate: creationDate, Context: ed.contextForIndexOrIdentify(eventContext)},
			})
		}
	}
	if willAddFullEvent && ed.shouldSample(samplingRatio) {
		ed.outbox.addEvent(evt)
	}
	if debugEvent != nil && ed.shouldSample(samplingRatio) {
		ed.outbox.addEvent(debugEvent)
	}
}

func (ed *eventDispatcher) shouldDebugEvent(evt *EvaluationData) bool {
	if evt.DebugEventsUntilDate == 0 {
		return false
	}
	// The "last known past time" comes from the last HTTP response we got from the server.
	// In case the client's time is set wrong, at least we know that any expiration date
	// earlier than that point is definitely in the past.  If there's any discrepancy, we
	// want to err on the side of cutting off event debugging sooner.
	return evt.DebugEventsUntilDate > ed.lastKnownPastTime &&
		evt.DebugEventsUntilDate > ed.currentTimestampFn()
}

// Signal that we would like to do a flush as soon as possible.
func (ed *eventDispatcher) triggerFlush(completed chan struct{}) {
	// Is there anything to flush?
	totalEventCount := len(ed.outbox.events)
	if ed.outbox.summarizer.snapshot().hasCounters() {
		totalEventCount++
	}
	if ed.cooldown.inCooldown() {
		ed.discardPayloadInCooldown(completed, totalEventCount)
		return
	}
	if totalEventCount == 0 {
		ed.eventsInLastBatch = 0
		return
	}
	payload := ed.outbox.getPayload(completed)
	payload.token = ed.cooldown.beginDelivery()
	ed.workersGroup.Add(1) // Increment the count of active flushes
	select {
	case ed.flushCh <- &payload:
		// If the channel wasn't full, then there is a worker available who will pick up
		// this flush payload and send it. The event outbox and summary state can now be
		// cleared from the main goroutine.
		ed.eventsInLastBatch = totalEventCount
		ed.outbox.clear()
	default:
		// We can't start a flush right now because we're waiting for one of the workers
		// to pick up the last one.  Do not reset the event outbox or summary state.
		ed.workersGroup.Done()
	}
}

func (ed *eventDispatcher) discardPayloadInCooldown(completed chan struct{}, totalEventCount int) {
	if completed != nil {
		defer close(completed)
	}
	// No batch reached the service, so the diagnostic batch-size stat must not report one.
	ed.eventsInLastBatch = 0
	if totalEventCount == 0 {
		return
	}
	hadContextIntroductions := false
	for _, e := range ed.outbox.events {
		switch e.(type) {
		case indexEvent, IdentifyEventData:
			hadContextIntroductions = true
		}
		if hadContextIntroductions {
			break
		}
	}
	ed.outbox.clear()
	if hadContextIntroductions {
		ed.userKeys.clear()
	}
	ed.config.EventMetrics.RecordEventsFailedSend(totalEventCount, EventSendFailureMetadata{DiscardedInCooldown: true})
	remaining := ed.cooldown.remaining().Round(time.Second)
	if !ed.warnedDiscardThisWindow {
		ed.warnedDiscardThisWindow = true
		ed.config.Loggers.Warnf("Discarded %d events: event delivery is cooling down for another %s",
			totalEventCount, remaining)
	} else {
		ed.config.Loggers.Debugf("Discarded %d events: event delivery is cooling down for another %s",
			totalEventCount, remaining)
	}
}

func (ed *eventDispatcher) sendDiagnosticsEvent(
	event ldvalue.Value,
) {
	payload := flushPayload{diagnosticEvent: event}
	ed.workersGroup.Add(1) // Increment the count of active flushes
	select {
	case ed.flushCh <- &payload:
		// If the channel wasn't full, then there is a worker available who will pick up
		// this flush payload and send it.
	default:
		// We can't start a flush right now because we're waiting for one of the workers
		// to pick up the last one. We'll just discard this diagnostic event - presumably
		// we'll send another one later anyway, and we don't want this kind of nonessential
		// data to cause any kind of back-pressure.
		ed.workersGroup.Done() // COVERAGE: no way to simulate this condition in unit tests
	}
}

func (ed *eventDispatcher) shouldSample(ratio ldvalue.OptionalInt) bool {
	if ed.config.forceSampling {
		return true
	}

	return ed.sampler.Sample(ratio.OrElse(1))
}

func (ed *eventDispatcher) contextForIndexOrIdentify(eventContext EventInputContext) EventInputContext {
	if !ed.config.OmitAnonymousContexts {
		return eventContext
	}
	if eventContext.preserialized != nil {
		// This is an event from PHP; we expect that SDK to have already done this filtering.
		return eventContext
	}
	c := eventContext.context
	partCount := c.IndividualContextCount()
	switch countAnonymousParts(c) {
	case 0:
		return eventContext
	case partCount:
		return EventInputContext{context: ldcontext.NewMulti()}
	case partCount - 1:
		return EventInputContext{context: onlyNonAnonymousPart(c)}
	}
	filteredParts := make([]ldcontext.Context, 0, partCount)
	for i := 0; i < partCount; i++ {
		if part := c.IndividualContextByIndex(i); !part.Anonymous() {
			filteredParts = append(filteredParts, part)
		}
	}
	return EventInputContext{context: ldcontext.NewMulti(filteredParts...)}
}

// indexKey returns the key cache entry for the context that an index event for eventContext carries.
// It is the fully-qualified key of the result of contextForIndexOrIdentify. The second return value
// is false when there is nothing to index.
//
// This runs for every evaluation and custom event. Thus it gets the key without building the filtered
// context. It allocates only when two or more parts are not anonymous and at least one part is
// anonymous. Then it allocates the key string.
func (ed *eventDispatcher) indexKey(eventContext EventInputContext) (string, bool) {
	c := eventContext.context
	if eventContext.preserialized != nil {
		return c.FullyQualifiedKey(), true
	}
	if c.Err() != nil {
		return "", false
	}
	if !ed.config.OmitAnonymousContexts {
		return c.FullyQualifiedKey(), true
	}
	partCount := c.IndividualContextCount()
	switch countAnonymousParts(c) {
	case 0:
		return c.FullyQualifiedKey(), true
	case partCount:
		return "", false
	case partCount - 1:
		return onlyNonAnonymousPart(c).FullyQualifiedKey(), true
	}
	return nonAnonymousMultiContextKey(c), true
}

func countAnonymousParts(c ldcontext.Context) int {
	count := 0
	for i := 0; i < c.IndividualContextCount(); i++ {
		if c.IndividualContextByIndex(i).Anonymous() {
			count++
		}
	}
	return count
}

// onlyNonAnonymousPart returns the first part of the context that is not anonymous. Call it only
// when exactly one part is not anonymous.
func onlyNonAnonymousPart(c ldcontext.Context) ldcontext.Context {
	for i := 0; i < c.IndividualContextCount(); i++ {
		if part := c.IndividualContextByIndex(i); !part.Anonymous() {
			return part
		}
	}
	return ldcontext.Context{}
}

// nonAnonymousMultiContextKey returns the fully-qualified key of the multi-context that the
// non-anonymous parts of the context make. It gives the same result as ldcontext.NewMulti, but it does
// not build the context. Call it only when two or more parts are not anonymous.
//
// A multi-context key is "kind1:key1:kind2:key2", with the parts sorted by kind. The parts of a
// multi-context are already sorted by kind. In each key, "%" and ":" are percent-encoded. The key of a
// single context of the default kind is the plain key. Thus that part needs the kind and the encoding.
// TestIndexKeyMatchesKeyOfContextForIndex compares this function with ldcontext.
func nonAnonymousMultiContextKey(c ldcontext.Context) string {
	size := 0
	for i := 0; i < c.IndividualContextCount(); i++ {
		size += len(c.IndividualContextByIndex(i).FullyQualifiedKey()) + len(ldcontext.DefaultKind) + 2
	}
	var b strings.Builder
	b.Grow(size)
	for i := 0; i < c.IndividualContextCount(); i++ {
		part := c.IndividualContextByIndex(i)
		if part.Anonymous() {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte(':')
		}
		if part.Kind() == ldcontext.DefaultKind {
			b.WriteString(string(ldcontext.DefaultKind))
			b.WriteByte(':')
			b.WriteString(strings.ReplaceAll(strings.ReplaceAll(part.Key(), "%", "%25"), ":", "%3A"))
		} else {
			b.WriteString(part.FullyQualifiedKey())
		}
	}
	return b.String()
}

func runFlushTask(ctx context.Context, config EventsConfiguration, formatter *eventOutputFormatter, flushCh <-chan *flushPayload,
	workersGroup *sync.WaitGroup, senderResultCh chan<- senderResult) {
	for {
		payload, more := <-flushCh
		if !more {
			// Channel has been closed - we're shutting down
			break
		}
		if !payload.diagnosticEvent.IsNull() {
			w := jwriter.NewWriter()
			payload.diagnosticEvent.WriteToJSONWriter(&w)
			bytes := w.Bytes()
			_ = config.EventSender.SendEventData(DiagnosticEventDataKind, bytes, 1)
		} else {
			bytes, count := formatter.makeOutputEvents(payload.events, payload.summary)
			if len(bytes) > 0 {
				result := config.EventSender.SendEventData(AnalyticsEventDataKind, bytes, count)
				if result.Success {
					config.EventMetrics.RecordEventsSent(count)
					config.EventMetrics.RecordEventsBytesSent(len(bytes))
				} else {
					config.EventMetrics.RecordEventsFailedSend(count, EventSendFailureMetadata{
						StatusCode: result.StatusCode,
					})
				}

				select {
				case <-ctx.Done():
				default:
					senderResultCh <- senderResult{result: result, token: payload.token}
				}
			}

		}

		if payload.completed != nil {
			close(payload.completed)
		}

		workersGroup.Done() // Decrement the count of in-progress flushes
	}
}
