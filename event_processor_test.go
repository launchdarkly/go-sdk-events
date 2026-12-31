package ldevents

import (
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/launchdarkly/go-sdk-common/v3/ldcontext"
	"github.com/launchdarkly/go-sdk-common/v3/ldmigration"
	"github.com/launchdarkly/go-sdk-common/v3/ldreason"
	"github.com/launchdarkly/go-sdk-common/v3/ldtime"
	"github.com/launchdarkly/go-sdk-common/v3/lduser"
	"github.com/launchdarkly/go-sdk-common/v3/ldvalue"

	"github.com/launchdarkly/go-test-helpers/v3/jsonhelpers"
	m "github.com/launchdarkly/go-test-helpers/v3/matchers"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Note about the structure of these tests:
//
// 1. It's desirable to keep each test as specific as possible, so that we're not making assertions
// about many details that are extraneous to the main subject of that test, as long as those details
// are more specifically covered by another test. So, for instance, tests that are about feature events
// or custom events are expected to also generate an index event as a side effect, but we should just
// assert that there is one, rather than checking every property of the index event - since we have
// TestIndexEventProperties for that purpose. That way, if there is a bug causing an index event
// property to be wrong, it will show up clearly in that test, rather than causing many failures
// all over the place.
//
// 2. For any tests where the full context JSON will appear in an event, we should use the
// withAndWithoutPrivateAttrs helper to run the test twice, first with a default configuration and
// then with an "all attributes private" configuration. This just verifies that it really is using
// the eventOutputFormatter and eventContextFormatter with the designated configuration when it
// serializes a context. More specific details of private attribute behavior are covered in the tests for
// eventOutputFormatter and eventContextFormatter.
//
// 3. It's preferable to use the matchers and combinators from the matchers package rather than
// the assert and require packages whenever there is (a) an assertion involving JSON values or (b)
// a set of related assertions like "property X equals ___, property Y equals ___" because they
// provide better failure output.

func withAndWithoutPrivateAttrs(t *testing.T, action func(*testing.T, EventsConfiguration)) {
	t.Run("without private attributes", func(t *testing.T) {
		action(t, basicConfigWithoutPrivateAttrs())
	})

	t.Run("with private attributes", func(t *testing.T) {
		config := basicConfigWithoutPrivateAttrs()
		config.AllAttributesPrivate = true
		action(t, config)
	})
}

func withFeatureEventOrCustomEvent(
	t *testing.T,
	action func(
		t *testing.T,
		sendEventFn func(EventProcessor, EventInputContext) (anyEventInput, ldtime.UnixMillisecondTime, []m.Matcher),
		finalEventMatchers []m.Matcher),
) {
	t.Run("from feature event", func(t *testing.T) {
		flag := FlagEventProperties{Key: "flagkey", Version: 11}
		action(t,
			func(ep EventProcessor, context EventInputContext) (anyEventInput, ldtime.UnixMillisecondTime, []m.Matcher) {
				fe := defaultEventFactory.NewEvaluationData(
					flag, context, testEvalDetailWithoutReason, false, ldvalue.Null(), "",
					ldvalue.OptionalInt{}, false,
				)
				ep.RecordEvaluation(fe)
				return fe, fe.CreationDate, nil
			},
			[]m.Matcher{anySummaryEvent()})
	})

	t.Run("from custom event", func(t *testing.T) {
		action(t,
			func(ep EventProcessor, context EventInputContext) (anyEventInput, ldtime.UnixMillisecondTime, []m.Matcher) {
				ce := defaultEventFactory.NewCustomEventData(
					"eventkey", context, ldvalue.Null(), false, 0, ldvalue.OptionalInt{},
				)
				ep.RecordCustomEvent(ce)
				return ce, ce.CreationDate, []m.Matcher{anyCustomEvent()}
			},
			nil)
	})
}

func TestIdentifyEventProperties(t *testing.T) {
	withAndWithoutPrivateAttrs(t, func(t *testing.T, config EventsConfiguration) {
		ep, es := createEventProcessorAndSender(config)
		defer ep.Close()

		context := basicContext()
		ie := defaultEventFactory.NewIdentifyEventData(context, ldvalue.OptionalInt{})
		ep.RecordIdentifyEvent(ie)
		ep.Flush()

		assertEventsReceived(t, es, m.JSONEqual(map[string]interface{}{
			"kind":         "identify",
			"creationDate": ie.CreationDate,
			"context":      contextJSON(context, config),
		}))
		es.assertNoMoreEvents(t)
	})
}

func TestMigrationOpEventProperties(t *testing.T) {
	config := basicConfigWithoutPrivateAttrs()
	config.forceSampling = true

	ep, es := createEventProcessorAndSender(config)
	defer ep.Close()

	now := ldtime.UnixMillisNow()

	context := basicContext()
	event := MigrationOpEventData{
		BaseEvent: BaseEvent{
			CreationDate: now,
			Context:      context,
		},
		Version:          ldvalue.NewOptionalInt(3),
		FlagKey:          "flag-key",
		Default:          ldmigration.Off,
		Op:               ldmigration.Write,
		Evaluation:       ldreason.NewEvaluationDetail(ldvalue.Bool(true), 0, ldreason.NewEvalReasonFallthrough()),
		SamplingRatio:    ldvalue.NewOptionalInt(100),
		ConsistencyCheck: ldmigration.NewConsistencyCheck(true, 10),
		Error:            map[ldmigration.Origin]struct{}{ldmigration.Old: {}},
		Invoked:          map[ldmigration.Origin]struct{}{ldmigration.Old: {}},
		Latency:          map[ldmigration.Origin]int{ldmigration.Old: 300, ldmigration.New: 400},
	}
	ep.RecordMigrationOpEvent(event)
	ep.Flush()

	assertEventsReceived(t, es, m.JSONEqual(map[string]interface{}{
		"kind":          "migration_op",
		"operation":     "write",
		"creationDate":  now,
		"samplingRatio": 100,
		"context":       context.context,
		"evaluation": map[string]interface{}{
			"key":       "flag-key",
			"value":     ldvalue.Bool(true),
			"version":   3,
			"variation": 0,
			"reason":    ldreason.NewEvalReasonFallthrough(),
			"default":   "off",
		},
		"measurements": []interface{}{
			map[string]interface{}{
				"key": "invoked",
				"values": map[string]interface{}{
					"old": true,
				},
			},
			map[string]interface{}{
				"key":           "consistent",
				"samplingRatio": 10,
				"value":         true,
			},
			map[string]interface{}{
				"key": "latency_ms",
				"values": map[string]interface{}{
					"old": 300,
					"new": 400,
				},
			},
			map[string]interface{}{
				"key": "error",
				"values": map[string]interface{}{
					"old": true,
				},
			},
		},
	}))
	es.assertNoMoreEvents(t)
}

func TestMigrationOpEventPropertiesWithoutOptionalMeasurements(t *testing.T) {
	config := basicConfigWithoutPrivateAttrs()
	config.forceSampling = true

	ep, es := createEventProcessorAndSender(config)
	defer ep.Close()

	now := ldtime.UnixMillisNow()

	context := basicContext()
	event := MigrationOpEventData{
		BaseEvent: BaseEvent{
			CreationDate: now,
			Context:      context,
		},
		FlagKey:       "flag-key",
		Default:       ldmigration.Off,
		Op:            ldmigration.Write,
		Evaluation:    ldreason.NewEvaluationDetail(ldvalue.Bool(true), 0, ldreason.NewEvalReasonFallthrough()),
		SamplingRatio: ldvalue.NewOptionalInt(100),
		Invoked:       map[ldmigration.Origin]struct{}{ldmigration.Old: {}, ldmigration.New: {}},
	}
	ep.RecordMigrationOpEvent(event)
	ep.Flush()

	assertEventsReceived(t, es, m.JSONEqual(map[string]interface{}{
		"kind":          "migration_op",
		"operation":     "write",
		"creationDate":  now,
		"samplingRatio": 100,
		"context":       context.context,
		"evaluation": map[string]interface{}{
			"key":       "flag-key",
			"value":     ldvalue.Bool(true),
			"variation": 0,
			"reason":    ldreason.NewEvalReasonFallthrough(),
			"default":   "off",
		},
		"measurements": []interface{}{
			map[string]interface{}{
				"key": "invoked",
				"values": map[string]interface{}{
					"old": true,
					"new": true,
				},
			},
		},
	}))
	es.assertNoMoreEvents(t)
}

func TestEventsCanBeDisabledThroughSamplingRatios(t *testing.T) {
	config := basicConfigWithoutPrivateAttrs()

	ep, es := createEventProcessorAndSender(config)
	defer ep.Close()

	now := ldtime.UnixMillisNow()

	context := basicContext()
	event := MigrationOpEventData{
		BaseEvent: BaseEvent{
			CreationDate: now,
			Context:      context,
		},
		FlagKey:          "flag-key",
		Default:          ldmigration.Off,
		Op:               ldmigration.Write,
		Evaluation:       ldreason.NewEvaluationDetail(ldvalue.Bool(true), 0, ldreason.NewEvalReasonFallthrough()),
		SamplingRatio:    ldvalue.NewOptionalInt(0),
		ConsistencyCheck: ldmigration.NewConsistencyCheck(true, 10),
		Error:            map[ldmigration.Origin]struct{}{ldmigration.Old: {}},
		Invoked:          map[ldmigration.Origin]struct{}{ldmigration.Old: {}},
		Latency:          map[ldmigration.Origin]int{ldmigration.Old: 300, ldmigration.New: 400},
	}
	ep.RecordMigrationOpEvent(event)

	data := ldvalue.ObjectBuild().SetString("thing", "stuff").Build()
	ce := defaultEventFactory.NewCustomEventData("eventkey", context, data, false, 0, ldvalue.NewOptionalInt(0))
	ep.RecordCustomEvent(ce)

	flag := FlagEventProperties{Key: "flagkey", Version: 11, DebugEventsUntilDate: ldtime.UnixMillisNow() + 1000000}
	fe := defaultEventFactory.NewEvaluationData(flag, context, testEvalDetailWithoutReason, false, ldvalue.Null(), "", ldvalue.NewOptionalInt(0), false)
	ep.RecordEvaluation(fe)

	ep.Flush()

	es.assertNoMoreEvents(t)
}

func TestEventsCanForceSampling(t *testing.T) {
	config := basicConfigWithoutPrivateAttrs()

	ep, es := createEventProcessorAndSender(config)
	defer ep.Close()

	now := ldtime.UnixMillisNow()
	base := BaseEvent{
		CreationDate: now,
		Context:      basicContext(),
	}

	migrationEvent := MigrationOpEventData{
		BaseEvent:        base,
		FlagKey:          "flag-key",
		Default:          ldmigration.Off,
		Op:               ldmigration.Write,
		Evaluation:       ldreason.NewEvaluationDetail(ldvalue.Bool(true), 0, ldreason.NewEvalReasonFallthrough()),
		SamplingRatio:    ldvalue.NewOptionalInt(0),
		ForceSampling:    true,
		ConsistencyCheck: ldmigration.NewConsistencyCheck(true, 10),
		Error:            map[ldmigration.Origin]struct{}{ldmigration.Old: {}},
		Invoked:          map[ldmigration.Origin]struct{}{ldmigration.Old: {}},
		Latency:          map[ldmigration.Origin]int{ldmigration.Old: 300, ldmigration.New: 400},
	}
	ep.RecordMigrationOpEvent(migrationEvent)
	ep.Flush()

	assertEventsReceived(
		t,
		es,
		m.AllOf(
			m.JSONOptProperty("kind").Should(m.Equal("migration_op")),
			m.JSONOptProperty("samplingRatio").Should(m.Equal(0)),
		),
	)

	featureEvent := EvaluationData{
		BaseEvent:     base,
		Key:           "flag-key",
		Variation:     ldvalue.OptionalInt{},
		Value:         ldvalue.String("on"),
		Default:       ldvalue.String("off"),
		Version:       ldvalue.NewOptionalInt(1),
		Reason:        ldreason.EvaluationReason{},
		SamplingRatio: ldvalue.NewOptionalInt(0),
		ForceSampling: true,
	}
	ep.RecordEvaluation(featureEvent)
	ep.Flush()

	assertEventsReceived(
		t,
		es,
		m.JSONOptProperty("kind").Should(m.Equal("index")),
		m.JSONOptProperty("kind").Should(m.Equal("summary")),
	)

	identityEvent := IdentifyEventData{
		BaseEvent:     base,
		SamplingRatio: ldvalue.NewOptionalInt(0),
		ForceSampling: true,
	}
	ep.RecordIdentifyEvent(identityEvent)
	ep.Flush()

	assertEventsReceived(t, es, m.JSONOptProperty("kind").Should(m.Equal("identify")))

	customEvent := CustomEventData{
		BaseEvent:     base,
		Key:           "custom",
		Data:          ldvalue.String("hi"),
		HasMetric:     false,
		SamplingRatio: ldvalue.NewOptionalInt(0),
		ForceSampling: true,
	}
	ep.RecordCustomEvent(customEvent)
	ep.Flush()

	assertEventsReceived(t, es, m.JSONOptProperty("kind").Should(m.Equal("custom")))
}

func TestFeatureEventIsSummarizedAndNotTrackedByDefault(t *testing.T) {
	withAndWithoutPrivateAttrs(t, func(t *testing.T, config EventsConfiguration) {
		ep, es := createEventProcessorAndSender(config)
		defer ep.Close()

		flag := FlagEventProperties{Key: "flagkey", Version: 11}
		fe := defaultEventFactory.NewEvaluationData(flag, basicContext(), testEvalDetailWithoutReason, false, ldvalue.Null(), "", ldvalue.OptionalInt{}, false)
		ep.RecordEvaluation(fe)
		ep.Flush()

		assertEventsReceived(t, es,
			anyIndexEvent(),
			summaryEventWithFlag(flag, summaryCounterPropsFromEval(testEvalDetailWithoutReason, 1)),
		)
		es.assertNoMoreEvents(t)
	})
}

func TestFeatureEventCanBeExcludeFromSummaries(t *testing.T) {
	withAndWithoutPrivateAttrs(t, func(t *testing.T, config EventsConfiguration) {
		ep, es := createEventProcessorAndSender(config)
		defer ep.Close()

		flag := FlagEventProperties{Key: "flagkey", Version: 11}
		fe := defaultEventFactory.NewEvaluationData(flag, basicContext(), testEvalDetailWithoutReason, false, ldvalue.Null(), "", ldvalue.OptionalInt{}, true)
		ep.RecordEvaluation(fe)
		ep.Flush()

		assertEventsReceived(t, es,
			anyIndexEvent(),
		)
		es.assertNoMoreEvents(t)
	})
}

func TestIndividualFeatureEventIsQueuedWhenTrackEventsIsTrue(t *testing.T) {
	withAndWithoutPrivateAttrs(t, func(t *testing.T, config EventsConfiguration) {
		ep, es := createEventProcessorAndSender(config)
		defer ep.Close()

		context := basicContext()
		flag := FlagEventProperties{Key: "flagkey", Version: 11, RequireFullEvent: true}
		fe := defaultEventFactory.NewEvaluationData(flag, context, testEvalDetailWithoutReason, false, ldvalue.Null(), "", ldvalue.OptionalInt{}, false)
		ep.RecordEvaluation(fe)
		ep.Flush()

		assertEventsReceived(t, es,
			anyIndexEvent(),
			featureEventWithAllProperties(fe, flag, contextJSON(context, config)),
			// Here we also check that the summary count is still the same regardless of TrackEvents
			summaryEventWithFlag(flag,
				summaryCounterPropsFromEval(testEvalDetailWithoutReason, 1)),
		)
		es.assertNoMoreEvents(t)
	})
}

func TestIndividualFeatureEventIsNotQueuedForOverrideAffectedEvaluation(t *testing.T) {
	withAndWithoutPrivateAttrs(t, func(t *testing.T, config EventsConfiguration) {
		ep, es := createEventProcessorAndSender(config)
		defer ep.Close()

		context := basicContext()
		flag := FlagEventProperties{Key: "flagkey", Version: 11, RequireFullEvent: true, OverrideAffected: true}
		fe := defaultEventFactory.NewEvaluationData(flag, context, testEvalDetailWithoutReason, false, ldvalue.Null(), "", ldvalue.OptionalInt{}, false)
		require.True(t, fe.OverrideAffected)
		ep.RecordEvaluation(fe)
		ep.Flush()

		// The summary still counts the evaluation, in a counter that carries the overrideAffected
		// marker, and the index event is still produced. There is no individual feature event even
		// though RequireFullEvent is true.
		assertEventsReceived(t, es,
			anyIndexEvent(),
			summaryEventWithFlag(flag,
				append(summaryCounterPropsFromEval(testEvalDetailWithoutReason, 1),
					m.JSONProperty("overrideAffected").Should(m.Equal(true)))),
		)
		es.assertNoMoreEvents(t)
	})
}

func TestDebugEventIsNotAddedForOverrideAffectedEvaluation(t *testing.T) {
	fakeTimeNow := ldtime.UnixMillisecondTime(1000000)
	config := basicConfigWithoutPrivateAttrs()
	config.currentTimeProvider = func() ldtime.UnixMillisecondTime { return fakeTimeNow }
	eventFactory := NewEventFactory(false, config.currentTimeProvider)

	ep, es := createEventProcessorAndSender(config)
	defer ep.Close()

	context := basicContext()
	futureTime := fakeTimeNow + 100
	flag := FlagEventProperties{Key: "flagkey", Version: 11, DebugEventsUntilDate: futureTime, OverrideAffected: true}
	fe := eventFactory.NewEvaluationData(flag, context, testEvalDetailWithoutReason, false, ldvalue.Null(), "", ldvalue.OptionalInt{}, false)
	ep.RecordEvaluation(fe)
	ep.Flush()

	// The flag is in debug mode, but the marked evaluation produces no debug event. The summary
	// still counts it.
	assertEventsReceived(t, es,
		anyIndexEvent(),
		summaryEventWithFlag(flag,
			append(summaryCounterPropsFromEval(testEvalDetailWithoutReason, 1),
				m.JSONProperty("overrideAffected").Should(m.Equal(true)))),
	)
	es.assertNoMoreEvents(t)
}

func TestOverrideAffectedAndUnmarkedEvaluationsAreCountedSeparately(t *testing.T) {
	withAndWithoutPrivateAttrs(t, func(t *testing.T, config EventsConfiguration) {
		ep, es := createEventProcessorAndSender(config)
		defer ep.Close()

		context := basicContext()
		flag := FlagEventProperties{Key: "flagkey", Version: 11}
		markedFlag := flag
		markedFlag.OverrideAffected = true
		unmarked := defaultEventFactory.NewEvaluationData(flag, context, testEvalDetailWithoutReason, false, ldvalue.Null(), "", ldvalue.OptionalInt{}, false)
		marked := defaultEventFactory.NewEvaluationData(markedFlag, context, testEvalDetailWithoutReason, false, ldvalue.Null(), "", ldvalue.OptionalInt{}, false)
		ep.RecordEvaluation(unmarked)
		ep.RecordEvaluation(marked)
		ep.RecordEvaluation(unmarked)
		ep.Flush()

		// The flag key, variation, and version are the same, but the marked evaluation accumulates
		// in its own counter. The overrideAffected key is present only on the marked counter.
		assertEventsReceived(t, es,
			anyIndexEvent(),
			summaryEventWithFlag(flag,
				append(summaryCounterPropsFromEval(testEvalDetailWithoutReason, 2),
					m.JSONOptProperty("overrideAffected").Should(m.JSONEqual(ldvalue.Null()))),
				append(summaryCounterPropsFromEval(testEvalDetailWithoutReason, 1),
					m.JSONProperty("overrideAffected").Should(m.Equal(true))),
			),
		)
		es.assertNoMoreEvents(t)
	})
}

func TestIndividualFeatureEventHasContextAttributesRedactedIfAnonymous(t *testing.T) {
	withAndWithoutPrivateAttrs(t, func(t *testing.T, config EventsConfiguration) {
		ep, es := createEventProcessorAndSender(config)
		defer ep.Close()

		context := ldcontext.NewBuilder(testContextKey).Anonymous(true).SetString("name", "Example name").SetInt("age", 42).Build()
		eventContext := Context(context)
		flag := FlagEventProperties{Key: "flagkey", Version: 11, RequireFullEvent: true}
		fe := defaultEventFactory.NewEvaluationData(flag, eventContext, testEvalDetailWithoutReason, false, ldvalue.Null(), "", ldvalue.OptionalInt{}, false)
		ep.RecordEvaluation(fe)
		ep.Flush()

		// No index event because the context is only anonymous, so after filtering it will not be valid.
		assertEventsReceived(t, es,
			anyIndexEvent(),
			featureEventWithAllProperties(fe, flag, contextJSON(eventContext, EventsConfiguration{AllAttributesPrivate: true})),
			// Here we also check that the summary count is still the same regardless of TrackEvents
			summaryEventWithFlag(flag,
				summaryCounterPropsFromEval(testEvalDetailWithoutReason, 1)),
		)
		es.assertNoMoreEvents(t)
	})
}

func TestIndexEventProperties(t *testing.T) {
	withFeatureEventOrCustomEvent(t,
		func(t *testing.T, sendEventFn func(EventProcessor, EventInputContext) (anyEventInput, ldtime.UnixMillisecondTime, []m.Matcher), finalEventMatchers []m.Matcher) {
			withAndWithoutPrivateAttrs(t, func(t *testing.T, config EventsConfiguration) {
				ep, es := createEventProcessorAndSender(config)
				defer ep.Close()

				context := basicContext()

				_, creationDate, allEventMatchers := sendEventFn(ep, context)
				ep.Flush()

				allEventMatchers = append(allEventMatchers,
					m.JSONEqual(map[string]interface{}{
						"kind":         "index",
						"creationDate": creationDate,
						"context":      contextJSON(context, config),
					}))
				allEventMatchers = append(allEventMatchers, finalEventMatchers...)
				assertEventsReceived(t, es, allEventMatchers...)
				es.assertNoMoreEvents(t)
			})
		})
}

func TestIndexEventContextKeysAreDeduplicatedForSameKind(t *testing.T) {
	withFeatureEventOrCustomEvent(t,
		func(t *testing.T, sendEventFn func(EventProcessor, EventInputContext) (anyEventInput, ldtime.UnixMillisecondTime, []m.Matcher), finalEventMatchers []m.Matcher) {
			withAndWithoutPrivateAttrs(t, func(t *testing.T, config EventsConfiguration) {
				ep, es := createEventProcessorAndSender(config)
				defer ep.Close()

				context := Context(ldcontext.New("my-key"))

				_, creationDate, allEventMatchers := sendEventFn(ep, context)
				_, _, moreMatchers := sendEventFn(ep, context)
				allEventMatchers = append(allEventMatchers, moreMatchers...)
				ep.Flush()

				allEventMatchers = append(allEventMatchers,
					m.JSONEqual(map[string]interface{}{
						"kind":         "index",
						"creationDate": creationDate,
						"context":      contextJSON(context, config),
					}))
				allEventMatchers = append(allEventMatchers, finalEventMatchers...)
				assertEventsReceived(t, es, allEventMatchers...)
				es.assertNoMoreEvents(t)
			})
		})
}

func TestIndexEventContextKeysAreDeduplicatedSeparatelyForDifferentKinds(t *testing.T) {
	withFeatureEventOrCustomEvent(t,
		func(t *testing.T, sendEventFn func(EventProcessor, EventInputContext) (anyEventInput, ldtime.UnixMillisecondTime, []m.Matcher), finalEventMatchers []m.Matcher) {
			withAndWithoutPrivateAttrs(t, func(t *testing.T, config EventsConfiguration) {
				ep, es := createEventProcessorAndSender(config)
				defer ep.Close()

				key := "my-key"
				context1 := Context(ldcontext.New(key))
				context2 := Context(ldcontext.NewWithKind("org", key))
				context3 := Context(ldcontext.NewMulti(ldcontext.New(key), ldcontext.NewWithKind("other", key)))

				_, creationDate1, allEventMatchers := sendEventFn(ep, context1)
				_, creationDate2, moreMatchers := sendEventFn(ep, context2)
				allEventMatchers = append(allEventMatchers, moreMatchers...)
				_, creationDate3, moreMatchers := sendEventFn(ep, context3)
				allEventMatchers = append(allEventMatchers, moreMatchers...)
				ep.Flush()

				allEventMatchers = append(allEventMatchers,
					m.JSONEqual(map[string]interface{}{
						"kind":         "index",
						"creationDate": creationDate1,
						"context":      contextJSON(context1, config),
					}),
					m.JSONEqual(map[string]interface{}{
						"kind":         "index",
						"creationDate": creationDate2,
						"context":      contextJSON(context2, config),
					}),
					m.JSONEqual(map[string]interface{}{
						"kind":         "index",
						"creationDate": creationDate3,
						"context":      contextJSON(context3, config),
					}))
				allEventMatchers = append(allEventMatchers, finalEventMatchers...)
				assertEventsReceived(t, es, allEventMatchers...)
				es.assertNoMoreEvents(t)
			})
		})
}

func TestDebugEventProperties(t *testing.T) {
	withAndWithoutPrivateAttrs(t, func(t *testing.T, config EventsConfiguration) {
		config.forceSampling = true
		ep, es := createEventProcessorAndSender(config)
		defer ep.Close()

		context := basicContext()
		flag := FlagEventProperties{Key: "flagkey", Version: 11, DebugEventsUntilDate: ldtime.UnixMillisNow() + 1000000}
		fe := defaultEventFactory.NewEvaluationData(flag, context, testEvalDetailWithoutReason, false, ldvalue.Null(), "", ldvalue.NewOptionalInt(2), false)
		ep.RecordEvaluation(fe)
		ep.Flush()

		assertEventsReceived(t, es,
			anyIndexEvent(),
			debugEventWithAllProperties(fe, flag, contextJSON(context, config)),
			anySummaryEvent(),
		)
		es.assertNoMoreEvents(t)
	})
}

func TestFeatureEventCanContainReason(t *testing.T) {
	config := basicConfigWithoutPrivateAttrs()
	ep, es := createEventProcessorAndSender(config)
	defer ep.Close()

	context := basicContext()
	flag := FlagEventProperties{Key: "flagkey", Version: 11, RequireFullEvent: true}
	fe := defaultEventFactory.NewEvaluationData(flag, context, testEvalDetailWithoutReason, false, ldvalue.Null(), "", ldvalue.OptionalInt{}, false)
	fe.Reason = ldreason.NewEvalReasonFallthrough()
	ep.RecordEvaluation(fe)
	ep.Flush()

	assertEventsReceived(t, es,
		anyIndexEvent(),
		featureEventWithAllProperties(fe, flag, contextJSON(context, config)),
		anySummaryEvent(),
	)
	es.assertNoMoreEvents(t)
}

func TestDebugEventIsAddedIfFlagIsTemporarilyInDebugMode(t *testing.T) {
	fakeTimeNow := ldtime.UnixMillisecondTime(1000000)
	config := basicConfigWithoutPrivateAttrs()
	config.currentTimeProvider = func() ldtime.UnixMillisecondTime { return fakeTimeNow }
	eventFactory := NewEventFactory(false, config.currentTimeProvider)

	ep, es := createEventProcessorAndSender(config)
	defer ep.Close()

	context := basicContext()
	futureTime := fakeTimeNow + 100
	flag := FlagEventProperties{Key: "flagkey", Version: 11, DebugEventsUntilDate: futureTime}
	fe := eventFactory.NewEvaluationData(flag, context, testEvalDetailWithoutReason, false, ldvalue.Null(), "", ldvalue.OptionalInt{}, false)
	ep.RecordEvaluation(fe)
	ep.Flush()

	assertEventsReceived(t, es,
		anyIndexEvent(),
		debugEventWithAllProperties(fe, flag, contextJSON(context, config)),
		summaryEventWithFlag(flag, summaryCounterPropsFromEval(testEvalDetailWithoutReason, 1)),
	)
	es.assertNoMoreEvents(t)
}

func TestEventCanBeBothTrackedAndDebugged(t *testing.T) {
	fakeTimeNow := ldtime.UnixMillisecondTime(1000000)
	config := basicConfigWithoutPrivateAttrs()
	config.currentTimeProvider = func() ldtime.UnixMillisecondTime { return fakeTimeNow }
	eventFactory := NewEventFactory(false, config.currentTimeProvider)

	ep, es := createEventProcessorAndSender(config)
	defer ep.Close()

	context := basicContext()
	futureTime := fakeTimeNow + 100
	flag := FlagEventProperties{Key: "flagkey", Version: 11, RequireFullEvent: true, DebugEventsUntilDate: futureTime}
	fe := eventFactory.NewEvaluationData(flag, context, testEvalDetailWithoutReason, false, ldvalue.Null(), "", ldvalue.OptionalInt{}, false)
	ep.RecordEvaluation(fe)
	ep.Flush()

	assertEventsReceived(t, es,
		anyIndexEvent(),
		featureEventWithAllProperties(fe, flag, contextJSON(context, config)),
		debugEventWithAllProperties(fe, flag, contextJSON(context, config)),
		summaryEventWithFlag(flag, summaryCounterPropsFromEval(testEvalDetailWithoutReason, 1)),
	)
	es.assertNoMoreEvents(t)
}

func TestDebugModeExpiresBasedOnClientTimeIfClientTimeIsLater(t *testing.T) {
	fakeTimeNow := ldtime.UnixMillisecondTime(1000000)
	config := basicConfigWithoutPrivateAttrs()
	config.currentTimeProvider = func() ldtime.UnixMillisecondTime { return fakeTimeNow }
	eventFactory := NewEventFactory(false, config.currentTimeProvider)

	ep, es := createEventProcessorAndSender(basicConfigWithoutPrivateAttrs())
	defer ep.Close()

	// Pick a server time that is somewhat behind the client time
	serverTime := fakeTimeNow - 20000
	es.result = EventSenderResult{Success: true, TimeFromServer: serverTime}

	// Send and flush an event we don't care about, just to set the last server time
	ie := eventFactory.NewIdentifyEventData(basicContext(), ldvalue.OptionalInt{})
	ep.RecordIdentifyEvent(ie)
	ep.Flush()
	assertEventsReceived(t, es, anyIdentifyEvent())

	// Now send an event with debug mode on, with a "debug until" time that is further in
	// the future than the server time, but in the past compared to the client.
	debugUntil := serverTime + 1000
	flag := FlagEventProperties{Key: "flagkey", Version: 11, DebugEventsUntilDate: debugUntil}
	fe := eventFactory.NewEvaluationData(flag, basicContext(), testEvalDetailWithoutReason, false, ldvalue.Null(), "", ldvalue.OptionalInt{}, false)
	ep.RecordEvaluation(fe)
	ep.Flush()

	// should get a summary event only, not a debug event
	assertEventsReceived(t, es, anySummaryEvent())
	es.assertNoMoreEvents(t)
}

func TestDebugModeExpiresBasedOnServerTimeIfServerTimeIsLater(t *testing.T) {
	fakeTimeNow := ldtime.UnixMillisecondTime(1000000)
	config := basicConfigWithoutPrivateAttrs()
	config.currentTimeProvider = func() ldtime.UnixMillisecondTime { return fakeTimeNow }
	eventFactory := NewEventFactory(false, config.currentTimeProvider)

	ep, es := createEventProcessorAndSender(basicConfigWithoutPrivateAttrs())
	defer ep.Close()

	// Pick a server time that is somewhat ahead of the client time
	serverTime := fakeTimeNow + 20000
	es.result = EventSenderResult{Success: true, TimeFromServer: serverTime}

	// Send and flush an event we don't care about, just to set the last server time
	ie := eventFactory.NewIdentifyEventData(basicContext(), ldvalue.OptionalInt{})
	ep.RecordIdentifyEvent(ie)
	ep.Flush()
	assertEventsReceived(t, es, anyIdentifyEvent())

	// Now send an event with debug mode on, with a "debug until" time that is further in
	// the future than the client time, but in the past compared to the server.
	debugUntil := serverTime - 1000
	flag := FlagEventProperties{Key: "flagkey", Version: 11, DebugEventsUntilDate: debugUntil}
	fe := eventFactory.NewEvaluationData(flag, basicContext(), testEvalDetailWithoutReason, false, ldvalue.Null(), "", ldvalue.OptionalInt{}, false)
	ep.RecordEvaluation(fe)
	ep.Flush()

	// should get a summary event only, not a debug event
	assertEventsReceived(t, es, anySummaryEvent())
	es.assertNoMoreEvents(t)
}

func TestNonTrackedEventsAreSummarized(t *testing.T) {
	ep, es := createEventProcessorAndSender(basicConfigWithoutPrivateAttrs())
	defer ep.Close()

	context := basicContext()
	flag1 := FlagEventProperties{Key: "flagkey1", Version: 11}
	flag2 := FlagEventProperties{Key: "flagkey2", Version: 22}
	flag1Eval := ldreason.NewEvaluationDetail(ldvalue.String("value1"), 2, noReason)
	flag2Eval := ldreason.NewEvaluationDetail(ldvalue.String("value2"), 3, noReason)
	fe1 := defaultEventFactory.NewEvaluationData(flag1, context, flag1Eval, false, ldvalue.Null(), "", ldvalue.OptionalInt{}, false)
	fe2 := defaultEventFactory.NewEvaluationData(flag2, context, flag2Eval, false, ldvalue.Null(), "", ldvalue.OptionalInt{}, false)
	fe3 := defaultEventFactory.NewEvaluationData(flag2, context, flag2Eval, false, ldvalue.Null(), "", ldvalue.OptionalInt{}, false)
	ep.RecordEvaluation(fe1)
	ep.RecordEvaluation(fe2)
	ep.RecordEvaluation(fe3)
	ep.Flush()

	assertEventsReceived(t, es, anyIndexEvent())

	assertEventsReceived(t, es, m.AllOf(
		m.JSONProperty("startDate").Should(equalNumericTime(fe1.CreationDate)),
		m.JSONProperty("endDate").Should(equalNumericTime(fe3.CreationDate)),
		summaryEventWithFlag(flag1, summaryCounterPropsFromEval(flag1Eval, 1)),
		summaryEventWithFlag(flag2, summaryCounterPropsFromEval(flag2Eval, 2)),
	))

	es.assertNoMoreEvents(t)
}

func TestCustomEventProperties(t *testing.T) {
	config := basicConfigWithoutPrivateAttrs()
	config.forceSampling = true
	ep, es := createEventProcessorAndSender(config)
	defer ep.Close()

	context := basicContext()
	data := ldvalue.ObjectBuild().SetString("thing", "stuff").Build()
	ce := defaultEventFactory.NewCustomEventData("eventkey", context, data, false, 0, ldvalue.NewOptionalInt(2))
	ep.RecordCustomEvent(ce)
	ep.Flush()

	customEventMatcher := m.JSONEqual(map[string]interface{}{
		"kind":          "custom",
		"creationDate":  ce.CreationDate,
		"key":           ce.Key,
		"data":          data,
		"samplingRatio": 2,
		"context":       context.context,
	})
	assertEventsReceived(t, es,
		anyIndexEvent(),
		customEventMatcher,
	)
	es.assertNoMoreEvents(t)
}

func TestCustomEventCanHaveMetricValue(t *testing.T) {
	config := basicConfigWithoutPrivateAttrs()
	ep, es := createEventProcessorAndSender(config)
	defer ep.Close()

	context := basicContext()
	data := ldvalue.ObjectBuild().SetString("thing", "stuff").Build()
	metric := float64(2.5)
	ce := defaultEventFactory.NewCustomEventData("eventkey", context, data, true, metric, ldvalue.OptionalInt{})
	ep.RecordCustomEvent(ce)
	ep.Flush()

	customEventMatcher := m.JSONEqual(map[string]interface{}{
		"kind":         "custom",
		"creationDate": ce.CreationDate,
		"key":          ce.Key,
		"data":         data,
		"metricValue":  metric,
		"context":      context.context,
	})
	assertEventsReceived(t, es,
		anyIndexEvent(),
		customEventMatcher,
	)
	es.assertNoMoreEvents(t)
}

func TestRawEventIsQueued(t *testing.T) {
	ep, es := createEventProcessorAndSender(basicConfigWithoutPrivateAttrs())
	defer ep.Close()

	rawData := json.RawMessage(`{"kind":"alias","arbitrary":["we","don't","care","what's","in","here"]}`)
	ep.RecordRawEvent(rawData)
	ep.Flush()
	ep.waitUntilInactive()

	assertEventsReceived(t, es, m.JSONEqual(rawData))
	es.assertNoMoreEvents(t)
}

func TestPeriodicFlush(t *testing.T) {
	config := basicConfigWithoutPrivateAttrs()
	config.FlushInterval = 10 * time.Millisecond
	ep, es := createEventProcessorAndSender(config)
	defer ep.Close()

	context := basicContext()
	ie := defaultEventFactory.NewIdentifyEventData(context, ldvalue.OptionalInt{})
	ep.RecordIdentifyEvent(ie)

	assertEventsReceived(t, es, identifyEventForContextKey(context.context.Key()))
	es.assertNoMoreEvents(t)
}

func TestBlockingFlush(t *testing.T) {
	ep, es := createEventProcessorAndSender(basicConfigWithoutPrivateAttrs())
	defer ep.Close()

	senderGateCh := make(chan struct{}, 1)
	senderWaitingCh := make(chan struct{}, 1)
	es.setGate(senderGateCh, senderWaitingCh)

	didFlush := make(chan struct{}, 1)
	go func() {
		<-senderWaitingCh
		time.Sleep(time.Millisecond * 100)
		didFlush <- struct{}{}
		senderGateCh <- struct{}{}
	}()

	ep.RecordIdentifyEvent(defaultEventFactory.NewIdentifyEventData(basicContext(), ldvalue.OptionalInt{}))
	success := ep.FlushBlocking(time.Second)

	assert.True(t, success)
	assert.NotEqual(t, 0, len(didFlush))
}

func TestBlockingFlushTimeout(t *testing.T) {
	ep, es := createEventProcessorAndSender(basicConfigWithoutPrivateAttrs())
	defer ep.Close()

	senderGateCh := make(chan struct{}, 1)
	senderWaitingCh := make(chan struct{}, 1)
	es.setGate(senderGateCh, senderWaitingCh)

	didFlush := make(chan struct{}, 1)
	go func() {
		<-senderWaitingCh
		time.Sleep(time.Millisecond * 500)
		didFlush <- struct{}{}
		senderGateCh <- struct{}{}
	}()

	ep.RecordIdentifyEvent(defaultEventFactory.NewIdentifyEventData(basicContext(), ldvalue.OptionalInt{}))
	success := ep.FlushBlocking(time.Millisecond * 50)

	assert.False(t, success)
	assert.Equal(t, 0, len(didFlush))
}

func TestBlockingFlushWithNoEvents(t *testing.T) {
	ep, _ := createEventProcessorAndSender(basicConfigWithoutPrivateAttrs())
	defer ep.Close()

	// Async Flush with no events should remain a safe no-op (completed == nil).
	ep.Flush()

	t.Run("positive timeout returns true immediately", func(t *testing.T) {
		assert.True(t, ep.FlushBlocking(time.Millisecond*50))
	})

	t.Run("zero timeout returns true without hanging", func(t *testing.T) {
		returned := make(chan bool, 1)
		go func() {
			returned <- ep.FlushBlocking(0)
		}()
		select {
		case ok := <-returned:
			assert.True(t, ok)
		case <-time.After(time.Second):
			t.Fatal("FlushBlocking(0) hung when there were no buffered events")
		}
	})

	t.Run("negative timeout returns true without hanging", func(t *testing.T) {
		returned := make(chan bool, 1)
		go func() {
			returned <- ep.FlushBlocking(-time.Second)
		}()
		select {
		case ok := <-returned:
			assert.True(t, ok)
		case <-time.After(time.Second):
			t.Fatal("FlushBlocking(-1s) hung when there were no buffered events")
		}
	})
}

func TestClosingEventProcessorForcesSynchronousFlush(t *testing.T) {
	ep, es := createEventProcessorAndSender(basicConfigWithoutPrivateAttrs())
	defer ep.Close()

	context := basicContext()
	ie := defaultEventFactory.NewIdentifyEventData(context, ldvalue.OptionalInt{})
	ep.RecordIdentifyEvent(ie)
	ep.Close()

	assertEventsReceived(t, es, identifyEventForContextKey(context.context.Key()))
	es.assertNoMoreEvents(t)
}

func TestPeriodicUserKeysFlush(t *testing.T) {
	// This test overrides the context key flush interval to a small value and verifies that a new
	// index event is generated for a context after the context keys have been flushed.
	config := basicConfigWithoutPrivateAttrs()
	config.UserKeysFlushInterval = time.Millisecond * 100
	ep, es := createEventProcessorAndSender(config)
	defer ep.Close()

	context := basicContext()
	event1 := defaultEventFactory.NewCustomEventData("event1", context, ldvalue.Null(), false, 0, ldvalue.OptionalInt{})
	event2 := defaultEventFactory.NewCustomEventData("event2", context, ldvalue.Null(), false, 0, ldvalue.OptionalInt{})
	ep.RecordCustomEvent(event1)
	ep.RecordCustomEvent(event2)
	ep.Flush()

	// We're relying on the context key flush not happening in between event1 and event2, so we should get
	// a single index event for the context.
	assertEventsReceived(t, es,
		indexEventForContextKey(context.context.Key()),
		customEventWithEventKey("event1"),
		customEventWithEventKey("event2"),
	)

	// Now wait long enough for the context key cache to be flushed
	<-time.After(200 * time.Millisecond)

	// Referencing the same context in a new event should produce a new index event
	event3 := defaultEventFactory.NewCustomEventData("event3", context, ldvalue.Null(), false, 0, ldvalue.OptionalInt{})
	ep.RecordCustomEvent(event3)
	ep.Flush()
	assertEventsReceived(t, es,
		indexEventForContextKey(context.context.Key()),
		customEventWithEventKey("event3"),
	)
	es.assertNoMoreEvents(t)
}

func TestNothingIsSentIfThereAreNoEvents(t *testing.T) {
	ep, es := createEventProcessorAndSender(basicConfigWithoutPrivateAttrs())
	defer ep.Close()

	ep.FlushBlocking(time.Second)

	es.assertNoMoreEvents(t)
}

func TestDiagnosticInitEventIsSent(t *testing.T) {
	id := NewDiagnosticID("sdkkey")
	startTime := time.Now()
	diagnosticsManager := NewDiagnosticsManager(id, ldvalue.Null(), ldvalue.Null(), startTime, nil)
	config := basicConfigWithoutPrivateAttrs()
	config.DiagnosticsManager = diagnosticsManager

	ep, es := createEventProcessorAndSender(config)
	defer ep.Close()

	event := es.awaitDiagnosticEvent(t)
	m.In(t).Assert(event, m.AllOf(
		eventKindIs("diagnostic-init"),
		m.JSONProperty("creationDate").Should(equalNumericTime(ldtime.UnixMillisFromTime(startTime))),
	))
	es.assertNoMoreDiagnosticEvents(t)
}

func TestDiagnosticPeriodicEventsAreSent(t *testing.T) {
	id := NewDiagnosticID("sdkkey")
	startTime := time.Now()
	diagnosticsManager := NewDiagnosticsManager(id, ldvalue.Null(), ldvalue.Null(), startTime, nil)
	config := basicConfigWithoutPrivateAttrs()
	config.DiagnosticsManager = diagnosticsManager
	config.forceDiagnosticRecordingInterval = 100 * time.Millisecond

	ep, es := createEventProcessorAndSender(config)
	defer ep.Close()

	// We use a channel for this because we can't predict exactly when the events will be sent
	initEvent := es.awaitDiagnosticEvent(t)
	m.In(t).Assert(initEvent, eventKindIs("diagnostic-init"))
	time0 := requireCreationDate(t, initEvent)

	event1 := es.awaitDiagnosticEvent(t)
	m.In(t).Assert(event1, eventKindIs("diagnostic"))
	time1 := requireCreationDate(t, event1)
	assert.True(t, time1-time0 >= 70, "event times should follow configured interval: %d, %d", time0, time1)

	event2 := es.awaitDiagnosticEvent(t)
	m.In(t).Assert(event2, eventKindIs("diagnostic"))
	time2 := requireCreationDate(t, event2)
	assert.True(t, time2-time1 >= 70, "event times should follow configured interval: %d, %d", time1, time2)
}

func TestDiagnosticPeriodicEventHasEventCounters(t *testing.T) {
	id := NewDiagnosticID("sdkkey")
	config := basicConfigWithoutPrivateAttrs()
	config.Capacity = 3
	config.forceDiagnosticRecordingInterval = 100 * time.Millisecond
	periodicEventGate := make(chan struct{})

	diagnosticsManager := NewDiagnosticsManager(id, ldvalue.Null(), ldvalue.Null(), time.Now(), periodicEventGate)
	config.DiagnosticsManager = diagnosticsManager

	ep, es := createEventProcessorAndSender(config)
	defer ep.Close()

	initEvent := es.awaitDiagnosticEvent(t)
	m.In(t).Assert(initEvent, eventKindIs("diagnostic-init"))

	context := Context(lduser.NewUser("userkey"))
	ep.RecordCustomEvent(defaultEventFactory.NewCustomEventData("key", context, ldvalue.Null(), false, 0, ldvalue.OptionalInt{}))
	ep.RecordCustomEvent(defaultEventFactory.NewCustomEventData("key", context, ldvalue.Null(), false, 0, ldvalue.OptionalInt{}))
	ep.RecordCustomEvent(defaultEventFactory.NewCustomEventData("key", context, ldvalue.Null(), false, 0, ldvalue.OptionalInt{}))
	ep.Flush()

	periodicEventGate <- struct{}{} // periodic event won't be sent until we do this

	event1 := es.awaitDiagnosticEvent(t)
	m.In(t).Assert(event1, m.AllOf(
		eventKindIs("diagnostic"),
		m.JSONProperty("eventsInLastBatch").Should(m.Equal(3)), // 1 index, 2 custom
		m.JSONProperty("droppedEvents").Should(m.Equal(1)),     // 3rd custom event was dropped
		m.JSONProperty("deduplicatedUsers").Should(m.Equal(2)),
	))

	periodicEventGate <- struct{}{}

	event2 := es.awaitDiagnosticEvent(t) // next periodic event - all counters should have been reset
	m.In(t).Assert(event2, m.AllOf(
		eventKindIs("diagnostic"),
		m.JSONProperty("eventsInLastBatch").Should(m.Equal(0)),
		m.JSONProperty("droppedEvents").Should(m.Equal(0)),
		m.JSONProperty("deduplicatedUsers").Should(m.Equal(0)),
	))
}

type mockEventMetrics struct {
	lock               sync.Mutex
	droppedCount       int
	sentCount          int
	failedSendCount    int
	lastFailedSendMeta EventSendFailureMetadata
	bytesSent          int
	lastPendingEvents  int
}

func (m *mockEventMetrics) RecordDroppedEvents(count int) {
	m.lock.Lock()
	defer m.lock.Unlock()
	m.droppedCount += count
}

func (m *mockEventMetrics) RecordEventsSent(count int) {
	m.lock.Lock()
	defer m.lock.Unlock()
	m.sentCount += count
}

func (m *mockEventMetrics) RecordEventsFailedSend(count int, metadata EventSendFailureMetadata) {
	m.lock.Lock()
	defer m.lock.Unlock()
	m.failedSendCount += count
	m.lastFailedSendMeta = metadata
}

func (m *mockEventMetrics) RecordEventsBytesSent(bytes int) {
	m.lock.Lock()
	defer m.lock.Unlock()
	m.bytesSent += bytes
}

func (m *mockEventMetrics) RecordPendingEvents(depth int) {
	m.lock.Lock()
	defer m.lock.Unlock()
	m.lastPendingEvents = depth
}

func TestEventMetricsRecordsDroppedEventsFromOutbox(t *testing.T) {
	// Use RecordRawEvent to avoid side-effect events (index, summary) and get precise control.
	// Use a large enough capacity that the inbox channel (also sized to capacity) won't drop,
	// then fill the outbox to capacity and send one more to trigger a drop.
	metrics := &mockEventMetrics{}
	config := basicConfigWithoutPrivateAttrs()
	config.Capacity = 3
	config.EventMetrics = metrics

	ep, es := createEventProcessorAndSender(config)
	defer ep.Close()

	// Send events one at a time, draining the inbox between each to ensure all reach the outbox.
	for i := 0; i < 4; i++ {
		ep.RecordRawEvent(json.RawMessage(fmt.Sprintf(`{"kind":"custom","key":"e%d"}`, i)))
		ep.waitUntilInactive()
	}
	ep.Flush()
	ep.waitUntilInactive()

	// Drain the sent events
	for {
		if _, ok := es.tryAwaitEvent(); !ok {
			break
		}
	}

	// 3 events fill the outbox, 4th is dropped
	assert.Equal(t, 1, metrics.droppedCount)
}

func TestEventMetricsNilDoesNotPanic(t *testing.T) {
	// Verify that not setting EventMetrics doesn't cause panics when events are dropped
	config := basicConfigWithoutPrivateAttrs()
	config.Capacity = 1

	ep, es := createEventProcessorAndSender(config)
	defer ep.Close()

	ep.RecordRawEvent(json.RawMessage(`{"kind":"custom","key":"e1"}`))
	ep.waitUntilInactive()
	ep.RecordRawEvent(json.RawMessage(`{"kind":"custom","key":"e2"}`))
	ep.waitUntilInactive()
	ep.Flush()
	ep.waitUntilInactive()

	// Drain events - we just care that it didn't panic
	for {
		if _, ok := es.tryAwaitEvent(); !ok {
			break
		}
	}
}

func TestEventMetricsRecordsMultipleDrops(t *testing.T) {
	// Verify that the dropped count accumulates across multiple overflow events.
	metrics := &mockEventMetrics{}
	config := basicConfigWithoutPrivateAttrs()
	config.Capacity = 2
	config.EventMetrics = metrics

	ep, es := createEventProcessorAndSender(config)
	defer ep.Close()

	// Fill outbox to capacity, then send 3 more events that should all be dropped
	for i := 0; i < 5; i++ {
		ep.RecordRawEvent(json.RawMessage(fmt.Sprintf(`{"kind":"custom","key":"e%d"}`, i)))
		ep.waitUntilInactive()
	}
	ep.Flush()
	ep.waitUntilInactive()

	// Drain the sent events
	for {
		if _, ok := es.tryAwaitEvent(); !ok {
			break
		}
	}

	// 2 events fill the outbox, 3 are dropped
	assert.Equal(t, 3, metrics.droppedCount)
}

func TestEventMetricsRecordsEventsSent(t *testing.T) {
	// Verify that successfully sent events are recorded via EventMetrics.
	metrics := &mockEventMetrics{}
	config := basicConfigWithoutPrivateAttrs()
	config.EventMetrics = metrics

	ep, es := createEventProcessorAndSender(config)
	defer ep.Close()

	ep.RecordRawEvent(json.RawMessage(`{"kind":"custom","key":"e1"}`))
	ep.RecordRawEvent(json.RawMessage(`{"kind":"custom","key":"e2"}`))
	ep.Flush()
	ep.waitUntilInactive()

	// Drain the sent events
	for {
		if _, ok := es.tryAwaitEvent(); !ok {
			break
		}
	}

	// 2 raw events + 1 summary event = 3 events sent
	// (the summary is auto-generated by the event processor on flush)
	assert.Equal(t, 2, metrics.sentCount)
	assert.Greater(t, metrics.bytesSent, 0)
}

func TestEventMetricsRecordsPendingEvents(t *testing.T) {
	metrics := &mockEventMetrics{}
	config := basicConfigWithoutPrivateAttrs()
	config.EventMetrics = metrics

	ep, es := createEventProcessorAndSender(config)
	defer ep.Close()

	// Add 3 events one at a time and verify depth increases
	ep.RecordRawEvent(json.RawMessage(`{"kind":"custom","key":"e1"}`))
	ep.waitUntilInactive()
	assert.Equal(t, 1, metrics.lastPendingEvents)

	ep.RecordRawEvent(json.RawMessage(`{"kind":"custom","key":"e2"}`))
	ep.waitUntilInactive()
	assert.Equal(t, 2, metrics.lastPendingEvents)

	ep.RecordRawEvent(json.RawMessage(`{"kind":"custom","key":"e3"}`))
	ep.waitUntilInactive()
	assert.Equal(t, 3, metrics.lastPendingEvents)

	// After flush, depth should be 0
	ep.Flush()
	ep.waitUntilInactive()

	// Drain sent events
	for {
		if _, ok := es.tryAwaitEvent(); !ok {
			break
		}
	}

	assert.Equal(t, 0, metrics.lastPendingEvents)
}

func TestEventMetricsRecordsEventsFailedSend(t *testing.T) {
	metrics := &mockEventMetrics{}
	config := basicConfigWithoutPrivateAttrs()
	config.EventMetrics = metrics

	ep, es := createEventProcessorAndSender(config)
	defer ep.Close()

	// Configure the mock sender to return failure
	es.setResult(EventSenderResult{Success: false})

	ep.RecordRawEvent(json.RawMessage(`{"kind":"custom","key":"e1"}`))
	ep.RecordRawEvent(json.RawMessage(`{"kind":"custom","key":"e2"}`))
	ep.Flush()
	ep.waitUntilInactive()

	assert.Equal(t, 0, metrics.sentCount)
	assert.Equal(t, 2, metrics.failedSendCount)
}

func TestEventsAreKeptInBufferIfAllFlushWorkersAreBusy(t *testing.T) {
	// Note that in the current implementation, although the intention was that we would cancel a flush
	// if there's not an available flush worker, instead what happens is that we will queue *one* flush
	// in that case, and then cancel the *next* flush if the workers are still busy. This is because the
	// flush payload channel has a buffer size of 1, rather than zero. The test below verifies the
	// current behavior.

	user1 := Context(lduser.NewUser("user1"))
	user2 := Context(lduser.NewUser("user2"))
	user3 := Context(lduser.NewUser("user3"))

	ep, es := createEventProcessorAndSender(basicConfigWithoutPrivateAttrs())
	defer ep.Close()

	senderGateCh := make(chan struct{}, maxFlushWorkers)
	senderWaitingCh := make(chan struct{}, maxFlushWorkers)
	es.setGate(senderGateCh, senderWaitingCh)

	arbitraryContext := Context(ldcontext.New("other"))
	for i := 0; i < maxFlushWorkers; i++ {
		ep.RecordIdentifyEvent(defaultEventFactory.NewIdentifyEventData(arbitraryContext, ldvalue.OptionalInt{}))
		ep.Flush()
		_ = es.awaitEvent(t) // we don't need to see this payload, just throw it away
	}

	// Each of the worker goroutines should now be blocked waiting for senderGateCh. We can tell when
	// they have all gotten to that point because they have posted to senderReadyCh.
	for i := 0; i < maxFlushWorkers; i++ {
		<-senderWaitingCh
	}
	es.assertNoMoreEvents(t)
	assert.Equal(t, maxFlushWorkers, es.getPayloadCount())

	// Now, put an event in the buffer and try to flush again. In the current implementation (see
	// above) this payload gets queued in a holding area, and will be flushed after a worker
	// becomes free.
	extraEvent1 := defaultEventFactory.NewIdentifyEventData(user1, ldvalue.OptionalInt{})
	ep.RecordIdentifyEvent(extraEvent1)
	ep.Flush()

	// Do an additional flush with another event. This time, the event processor should see that there's
	// no space available and simply ignore the flush request. There's no way to verify programmatically
	// that this has happened, so just give it a short delay.
	extraEvent2 := defaultEventFactory.NewIdentifyEventData(user2, ldvalue.OptionalInt{})
	ep.RecordIdentifyEvent(extraEvent2)
	ep.Flush()
	<-time.After(100 * time.Millisecond)
	es.assertNoMoreEvents(t)

	// Enqueue a third event. The current payload should now be extraEvent2 + extraEvent3.
	extraEvent3 := defaultEventFactory.NewIdentifyEventData(user3, ldvalue.OptionalInt{})
	ep.RecordIdentifyEvent(extraEvent3)

	// Now allow the workers to unblock.
	for i := 0; i < maxFlushWorkers; i++ {
		senderGateCh <- struct{}{}
	}

	// The first unblocked worker should pick up the queued payload with event1.
	senderGateCh <- struct{}{}
	assertEventsReceived(t, es, identifyEventForContextKey(user1.context.Key()))

	// Now a flush should succeed and send the current payload.
	senderGateCh <- struct{}{}
	ep.Flush()
	assertEventsReceived(t, es,
		identifyEventForContextKey(user2.context.Key()),
		identifyEventForContextKey(user3.context.Key()),
	)
	assert.Equal(t, maxFlushWorkers+2, es.getPayloadCount())
}

func TestAnonymousContextInMultiContextIsOmitted(t *testing.T) {
	config := basicConfigWithoutPrivateAttrs()
	config.OmitAnonymousContexts = true

	ep, es := createEventProcessorAndSender(config)
	defer ep.Close()

	anonContext := ldcontext.NewBuilder("anon-context").Kind("potato").Anonymous(true).Build()
	nonAnonContext := ldcontext.New("non-anon-context")

	multiContext := ldcontext.NewMulti(anonContext, nonAnonContext)

	ie := defaultEventFactory.NewIdentifyEventData(EventInputContext{
		context: multiContext,
	}, ldvalue.OptionalInt{})
	ep.RecordIdentifyEvent(ie)

	ep.Flush()

	assertEventsReceived(t, es, m.JSONEqual(map[string]interface{}{
		"kind":         "identify",
		"creationDate": ie.CreationDate,
		"context":      contextJSON(EventInputContext{context: nonAnonContext}, config),
	}))
	es.assertNoMoreEvents(t)
}

func TestContextWithOnlyAnonymousEmitsNoIdentify(t *testing.T) {
	anonContextA := ldcontext.NewBuilder("a").Kind("a").Anonymous(true).Build()
	anonContextB := ldcontext.NewBuilder("b").Kind("b").Anonymous(true).Build()
	multiAnonContext := ldcontext.NewMulti(anonContextA, anonContextB)

	contextsToTest := []struct {
		context ldcontext.Context
		name    string
	}{
		{context: anonContextA, name: "single anonymous context"},
		{context: multiAnonContext, name: "multi anonymous context"},
	}

	for _, testContext := range contextsToTest {
		t.Run(testContext.name, func(t *testing.T) {
			config := basicConfigWithoutPrivateAttrs()
			config.OmitAnonymousContexts = true

			ep, es := createEventProcessorAndSender(config)
			defer ep.Close()

			ie := defaultEventFactory.NewIdentifyEventData(EventInputContext{
				context: testContext.context,
			}, ldvalue.OptionalInt{})
			ep.RecordIdentifyEvent(ie)

			ep.Flush()

			es.assertNoMoreEvents(t)
		})
	}
}

func TestPreserializedIdentifyEventDoesNotRedactAnonymousContexts(t *testing.T) {
	// When a preserialized context is provided, then no modifications are done to it.
	anonContextA := ldcontext.NewBuilder("a").Kind("a").Anonymous(true).Build()
	anonContextB := ldcontext.NewBuilder("b").Kind("b").Anonymous(true).Build()
	multiAnonContext := ldcontext.NewMulti(anonContextA, anonContextB)

	contextsToTest := []struct {
		context ldcontext.Context
		name    string
	}{
		{context: anonContextA, name: "single anonymous context"},
		{context: multiAnonContext, name: "multi anonymous context"},
	}

	for _, testContext := range contextsToTest {
		t.Run(testContext.name, func(t *testing.T) {
			config := basicConfigWithoutPrivateAttrs()
			config.OmitAnonymousContexts = true

			ep, es := createEventProcessorAndSender(config)
			defer ep.Close()

			rawJSON := json.RawMessage(testContext.context.JSONString())
			ie := defaultEventFactory.NewIdentifyEventData(EventInputContext{
				preserialized: rawJSON,
			}, ldvalue.OptionalInt{})
			ep.RecordIdentifyEvent(ie)

			ep.Flush()

			assertEventsReceived(t, es, m.JSONEqual(map[string]interface{}{
				"kind":         "identify",
				"creationDate": ie.CreationDate,
				"context":      contextJSON(EventInputContext{preserialized: rawJSON}, config),
			}))

			es.assertNoMoreEvents(t)
		})
	}
}

func TestEventsStillEmitIndexEventsWithAnonymousContexts(t *testing.T) {
	// When a preserialized context is provided, then no modifications are done to it.
	anonContextA := ldcontext.NewBuilder("a").Kind("a").Anonymous(true).Build()
	anonContextB := ldcontext.NewBuilder("b").Kind("b").Anonymous(true).Build()
	multiAnonContext := ldcontext.NewMulti(anonContextA, anonContextB)

	contextsToTest := []struct {
		context ldcontext.Context
		name    string
	}{
		{context: anonContextA, name: "single anonymous context"},
		{context: multiAnonContext, name: "multi anonymous context"},
	}

	for _, testContext := range contextsToTest {
		t.Run(testContext.name, func(t *testing.T) {
			config := basicConfigWithoutPrivateAttrs()
			config.OmitAnonymousContexts = true

			ep, es := createEventProcessorAndSender(config)
			defer ep.Close()

			rawJSON := json.RawMessage(testContext.context.JSONString())
			ce := defaultEventFactory.NewCustomEventData("key", EventInputContext{
				preserialized: rawJSON,
			}, ldvalue.String("hi"), false, 1, ldvalue.OptionalInt{})
			ep.RecordCustomEvent(ce)

			ep.Flush()

			// The index event has the preserialized context as it is, with its anonymous parts.
			assertEventsReceived(t, es,
				m.JSONEqual(map[string]interface{}{
					"kind":         "index",
					"creationDate": ce.CreationDate,
					"context":      contextJSON(EventInputContext{preserialized: rawJSON}, config),
				}),
				m.JSONOptProperty("kind").Should(m.Equal("custom")))

			es.assertNoMoreEvents(t)
		})
	}
}

func TestOmittedAnonymousContextsDoNotDisplaceKnownContextKeys(t *testing.T) {
	withFeatureEventOrCustomEvent(t,
		func(t *testing.T, sendEventFn func(EventProcessor, EventInputContext) (anyEventInput, ldtime.UnixMillisecondTime, []m.Matcher), finalEventMatchers []m.Matcher) {
			config := basicConfigWithoutPrivateAttrs()
			config.OmitAnonymousContexts = true
			config.UserKeysCapacity = 2

			ep, es := createEventProcessorAndSender(config)
			defer ep.Close()

			knownContext := Context(ldcontext.New("known-key"))

			// See the known context, then as many distinct anonymous contexts as the key cache
			// holds, then the known context again.
			_, creationDate, allEventMatchers := sendEventFn(ep, knownContext)
			for i := 0; i < config.UserKeysCapacity; i++ {
				anonContext := Context(ldcontext.NewBuilder(fmt.Sprintf("anon-key-%d", i)).Anonymous(true).Build())
				_, _, moreMatchers := sendEventFn(ep, anonContext)
				allEventMatchers = append(allEventMatchers, moreMatchers...)
			}
			_, _, moreMatchers := sendEventFn(ep, knownContext)
			allEventMatchers = append(allEventMatchers, moreMatchers...)
			ep.Flush()

			// The known context is indexed once, and the anonymous contexts are not indexed.
			allEventMatchers = append(allEventMatchers,
				m.JSONEqual(map[string]interface{}{
					"kind":         "index",
					"creationDate": creationDate,
					"context":      contextJSON(knownContext, config),
				}))
			allEventMatchers = append(allEventMatchers, finalEventMatchers...)
			assertEventsReceived(t, es, allEventMatchers...)
			es.assertNoMoreEvents(t)
		})
}

func TestIndexEventsForPartlyAnonymousContextsAreDeduplicatedByNonAnonymousParts(t *testing.T) {
	withFeatureEventOrCustomEvent(t,
		func(t *testing.T, sendEventFn func(EventProcessor, EventInputContext) (anyEventInput, ldtime.UnixMillisecondTime, []m.Matcher), finalEventMatchers []m.Matcher) {
			config := basicConfigWithoutPrivateAttrs()
			config.OmitAnonymousContexts = true

			ep, es := createEventProcessorAndSender(config)
			defer ep.Close()

			orgContext := ldcontext.NewWithKind("org", "org-key")

			// Send events for several multi-contexts that differ only in their anonymous part.
			var creationDate ldtime.UnixMillisecondTime
			var allEventMatchers []m.Matcher
			for i := 0; i < 3; i++ {
				anonContext := ldcontext.NewBuilder(fmt.Sprintf("anon-key-%d", i)).Anonymous(true).Build()
				_, date, moreMatchers := sendEventFn(ep, Context(ldcontext.NewMulti(anonContext, orgContext)))
				if i == 0 {
					creationDate = date
				}
				allEventMatchers = append(allEventMatchers, moreMatchers...)
			}
			ep.Flush()

			// The non-anonymous part is indexed once.
			allEventMatchers = append(allEventMatchers,
				m.JSONEqual(map[string]interface{}{
					"kind":         "index",
					"creationDate": creationDate,
					"context":      contextJSON(Context(orgContext), config),
				}))
			allEventMatchers = append(allEventMatchers, finalEventMatchers...)
			assertEventsReceived(t, es, allEventMatchers...)
			es.assertNoMoreEvents(t)
		})
}

func TestIdentifyEventSuppressesIndexEventForPartlyAnonymousContext(t *testing.T) {
	withFeatureEventOrCustomEvent(t,
		func(t *testing.T, sendEventFn func(EventProcessor, EventInputContext) (anyEventInput, ldtime.UnixMillisecondTime, []m.Matcher), finalEventMatchers []m.Matcher) {
			config := basicConfigWithoutPrivateAttrs()
			config.OmitAnonymousContexts = true

			ep, es := createEventProcessorAndSender(config)
			defer ep.Close()

			anonContext := ldcontext.NewBuilder("anon-key").Anonymous(true).Build()
			multiContext := Context(ldcontext.NewMulti(anonContext, ldcontext.NewWithKind("org", "org-key")))

			// Identify the context, then send an event for the same context.
			ep.RecordIdentifyEvent(defaultEventFactory.NewIdentifyEventData(multiContext, ldvalue.OptionalInt{}))
			_, _, allEventMatchers := sendEventFn(ep, multiContext)
			ep.Flush()

			// The identify event carries the context, so no index event follows it.
			allEventMatchers = append(allEventMatchers, identifyEventForContextKey("org-key"))
			allEventMatchers = append(allEventMatchers, finalEventMatchers...)
			assertEventsReceived(t, es, allEventMatchers...)
			es.assertNoMoreEvents(t)
		})
}

func TestNoIndexEventsForMultiContextsWithOnlyAnonymousParts(t *testing.T) {
	withFeatureEventOrCustomEvent(t,
		func(t *testing.T, sendEventFn func(EventProcessor, EventInputContext) (anyEventInput, ldtime.UnixMillisecondTime, []m.Matcher), finalEventMatchers []m.Matcher) {
			config := basicConfigWithoutPrivateAttrs()
			config.OmitAnonymousContexts = true

			ep, es := createEventProcessorAndSender(config)
			defer ep.Close()

			anonMultiContext := Context(ldcontext.NewMulti(
				ldcontext.NewBuilder("anon-key").Anonymous(true).Build(),
				ldcontext.NewBuilder("anon-org-key").Kind("org").Anonymous(true).Build(),
			))

			_, _, allEventMatchers := sendEventFn(ep, anonMultiContext)
			_, _, moreMatchers := sendEventFn(ep, anonMultiContext)
			allEventMatchers = append(allEventMatchers, moreMatchers...)
			ep.Flush()

			allEventMatchers = append(allEventMatchers, finalEventMatchers...)
			assertEventsReceived(t, es, allEventMatchers...)
			es.assertNoMoreEvents(t)
		})
}

func TestIndexEventsForPartlyAnonymousContextsWithManyKindsAreDeduplicatedByNonAnonymousParts(t *testing.T) {
	withFeatureEventOrCustomEvent(t,
		func(t *testing.T, sendEventFn func(EventProcessor, EventInputContext) (anyEventInput, ldtime.UnixMillisecondTime, []m.Matcher), finalEventMatchers []m.Matcher) {
			config := basicConfigWithoutPrivateAttrs()
			config.OmitAnonymousContexts = true

			ep, es := createEventProcessorAndSender(config)
			defer ep.Close()

			orgContext := ldcontext.NewWithKind("org", "org-key")
			deviceContext := ldcontext.NewWithKind("device", "device-key")

			// Two parts remain after the omission, so the index event has a multi-context.
			var creationDate ldtime.UnixMillisecondTime
			var allEventMatchers []m.Matcher
			for i := 0; i < 3; i++ {
				anonContext := ldcontext.NewBuilder(fmt.Sprintf("anon-key-%d", i)).Anonymous(true).Build()
				_, date, moreMatchers := sendEventFn(ep, Context(ldcontext.NewMulti(anonContext, orgContext, deviceContext)))
				if i == 0 {
					creationDate = date
				}
				allEventMatchers = append(allEventMatchers, moreMatchers...)
			}
			// The same non-anonymous parts without an anonymous part are already known.
			_, _, moreMatchers := sendEventFn(ep, Context(ldcontext.NewMulti(orgContext, deviceContext)))
			allEventMatchers = append(allEventMatchers, moreMatchers...)
			ep.Flush()

			allEventMatchers = append(allEventMatchers,
				m.JSONEqual(map[string]interface{}{
					"kind":         "index",
					"creationDate": creationDate,
					"context":      contextJSON(Context(ldcontext.NewMulti(orgContext, deviceContext)), config),
				}))
			allEventMatchers = append(allEventMatchers, finalEventMatchers...)
			assertEventsReceived(t, es, allEventMatchers...)
			es.assertNoMoreEvents(t)
		})
}

func TestPartlyAnonymousContextSharesCacheEntryWithItsNonAnonymousPart(t *testing.T) {
	withFeatureEventOrCustomEvent(t,
		func(t *testing.T, sendEventFn func(EventProcessor, EventInputContext) (anyEventInput, ldtime.UnixMillisecondTime, []m.Matcher), finalEventMatchers []m.Matcher) {
			config := basicConfigWithoutPrivateAttrs()
			config.OmitAnonymousContexts = true

			ep, es := createEventProcessorAndSender(config)
			defer ep.Close()

			orgContext := Context(ldcontext.NewWithKind("org", "org-key"))
			anonContext := ldcontext.NewBuilder("anon-key").Anonymous(true).Build()
			multiContext := Context(ldcontext.NewMulti(anonContext, orgContext.context))

			_, creationDate, allEventMatchers := sendEventFn(ep, orgContext)
			_, _, moreMatchers := sendEventFn(ep, multiContext)
			allEventMatchers = append(allEventMatchers, moreMatchers...)
			ep.Flush()

			allEventMatchers = append(allEventMatchers,
				m.JSONEqual(map[string]interface{}{
					"kind":         "index",
					"creationDate": creationDate,
					"context":      contextJSON(orgContext, config),
				}))
			allEventMatchers = append(allEventMatchers, finalEventMatchers...)
			assertEventsReceived(t, es, allEventMatchers...)
			es.assertNoMoreEvents(t)
		})
}

func TestIndexEventPrecedesTheEventThatCausedIt(t *testing.T) {
	anonContext := ldcontext.NewBuilder("anon-key").Anonymous(true).Build()
	orgContext := ldcontext.NewWithKind("org", "org-key")

	contextsToTest := []struct {
		name         string
		context      EventInputContext
		indexContext EventInputContext
	}{
		{"context without anonymous parts", Context(orgContext), Context(orgContext)},
		{"partly anonymous context", Context(ldcontext.NewMulti(anonContext, orgContext)), Context(orgContext)},
	}

	for _, testContext := range contextsToTest {
		t.Run(testContext.name, func(t *testing.T) {
			config := basicConfigWithoutPrivateAttrs()
			config.OmitAnonymousContexts = true

			ep, es := createEventProcessorAndSender(config)
			defer ep.Close()

			flag := FlagEventProperties{Key: "flagkey", Version: 11, RequireFullEvent: true}
			fe := defaultEventFactory.NewEvaluationData(flag, testContext.context, testEvalDetailWithoutReason,
				false, ldvalue.Null(), "", ldvalue.OptionalInt{}, false)
			ep.RecordEvaluation(fe)
			ce := defaultEventFactory.NewCustomEventData("eventkey", testContext.context, ldvalue.Null(), false, 0,
				ldvalue.OptionalInt{})
			ep.RecordCustomEvent(ce)
			ep.Flush()

			received := make([]json.RawMessage, 0, 4)
			for i := 0; i < 4; i++ {
				event, ok := es.tryAwaitEvent()
				require.True(t, ok, "timed out waiting for event %d; got: %s", i, jsonhelpers.ToJSONString(received))
				received = append(received, event)
			}
			m.In(t).Assert(received, m.Items(
				m.JSONEqual(map[string]interface{}{
					"kind":         "index",
					"creationDate": fe.CreationDate,
					"context":      contextJSON(testContext.indexContext, config),
				}),
				featureEventForFlag(flag),
				anyCustomEvent(),
				anySummaryEvent(),
			))
			es.assertNoMoreEvents(t)
		})
	}
}

func TestDeduplicatedContextsCountWithOmittedAnonymousContexts(t *testing.T) {
	anonContext := ldcontext.NewBuilder("anon-key").Anonymous(true).Build()
	orgContext := ldcontext.NewWithKind("org", "org-key")

	contextsToTest := []struct {
		name                 string
		contexts             []EventInputContext
		expectedDeduplicated int
	}{
		{
			// These contexts have nothing to index, so the cache does not deduplicate them.
			name:                 "anonymous context",
			contexts:             []EventInputContext{Context(anonContext), Context(anonContext), Context(anonContext)},
			expectedDeduplicated: 0,
		},
		{
			name: "partly anonymous contexts with different anonymous parts",
			contexts: []EventInputContext{
				Context(ldcontext.NewMulti(anonContext, orgContext)),
				Context(ldcontext.NewMulti(ldcontext.NewBuilder("other-anon-key").Anonymous(true).Build(), orgContext)),
				Context(orgContext),
			},
			expectedDeduplicated: 2,
		},
	}

	for _, testContext := range contextsToTest {
		t.Run(testContext.name, func(t *testing.T) {
			config := basicConfigWithoutPrivateAttrs()
			config.OmitAnonymousContexts = true
			config.forceDiagnosticRecordingInterval = 100 * time.Millisecond
			periodicEventGate := make(chan struct{})
			config.DiagnosticsManager = NewDiagnosticsManager(NewDiagnosticID("sdkkey"), ldvalue.Null(), ldvalue.Null(),
				time.Now(), periodicEventGate)

			ep, es := createEventProcessorAndSender(config)
			defer ep.Close()

			m.In(t).Assert(es.awaitDiagnosticEvent(t), eventKindIs("diagnostic-init"))

			for _, context := range testContext.contexts {
				ep.RecordCustomEvent(defaultEventFactory.NewCustomEventData("key", context, ldvalue.Null(), false, 0,
					ldvalue.OptionalInt{}))
			}
			ep.Flush()

			periodicEventGate <- struct{}{} // the periodic event waits for this

			m.In(t).Assert(es.awaitDiagnosticEvent(t), m.AllOf(
				eventKindIs("diagnostic"),
				m.JSONProperty("deduplicatedUsers").Should(m.Equal(testContext.expectedDeduplicated)),
			))
		})
	}
}

func TestIndexKeyMatchesKeyOfContextForIndex(t *testing.T) {
	anonUser := ldcontext.NewBuilder("anon-key").Anonymous(true).Build()
	anonOrg := ldcontext.NewBuilder("anon-org-key").Kind("org").Anonymous(true).Build()
	user := ldcontext.New("user-key")
	// The key of a user context in a multi-context has the kind and percent-encoding.
	userWithReservedChars := ldcontext.New("a:b%c")
	org := ldcontext.NewWithKind("org", "org:key%")
	device := ldcontext.NewWithKind("device", "device-key")
	zone := ldcontext.NewWithKind("zone", "zone-key")
	anonX := ldcontext.NewBuilder("x-key").Kind("x").Anonymous(true).Build()

	contexts := map[string]ldcontext.Context{
		"single":                               user,
		"single anonymous":                     anonUser,
		"invalid":                              ldcontext.New(""),
		"multi without anonymous parts":        ldcontext.NewMulti(user, org),
		"multi with only anonymous parts":      ldcontext.NewMulti(anonUser, anonOrg),
		"multi with one non-anonymous part":    ldcontext.NewMulti(anonUser, org),
		"multi with one non-anonymous user":    ldcontext.NewMulti(userWithReservedChars, anonOrg),
		"multi with two non-anonymous parts":   ldcontext.NewMulti(anonUser, org, device),
		"multi with a non-anonymous user":      ldcontext.NewMulti(userWithReservedChars, anonOrg, device, zone),
		"multi with anonymous parts in middle": ldcontext.NewMulti(user, anonOrg, device, anonX, zone),
		"multi with an invalid part":           ldcontext.NewMulti(anonUser, ldcontext.NewWithKind("org", "")),
	}

	for _, omit := range []bool{false, true} {
		for name, c := range contexts {
			t.Run(fmt.Sprintf("%s, omit anonymous contexts %t", name, omit), func(t *testing.T) {
				ed := &eventDispatcher{config: EventsConfiguration{OmitAnonymousContexts: omit}}
				indexContext := ed.contextForIndexOrIdentify(Context(c))

				key, ok := ed.indexKey(Context(c))

				assert.Equal(t, indexContext.context.Err() == nil, ok)
				if ok {
					assert.Equal(t, indexContext.context.FullyQualifiedKey(), key)
				}
			})
		}
	}
}

func TestIndexKeyAllocations(t *testing.T) {
	anonUser := ldcontext.NewBuilder("anon-key").Anonymous(true).Build()
	org := ldcontext.NewWithKind("org", "org-key")
	device := ldcontext.NewWithKind("device", "device-key")

	contextsToTest := []struct {
		name           string
		context        ldcontext.Context
		expectedAllocs float64
	}{
		{"no anonymous parts", ldcontext.NewMulti(org, device), 0},
		{"only anonymous parts", anonUser, 0},
		{"one non-anonymous part", ldcontext.NewMulti(anonUser, org), 0},
		// Only the key string is allocated.
		{"two non-anonymous parts", ldcontext.NewMulti(anonUser, org, device), 1},
	}

	ed := &eventDispatcher{config: EventsConfiguration{OmitAnonymousContexts: true}}
	for _, testContext := range contextsToTest {
		t.Run(testContext.name, func(t *testing.T) {
			eventContext := Context(testContext.context)
			allocs := testing.AllocsPerRun(100, func() { _, _ = ed.indexKey(eventContext) })
			assert.Equal(t, testContext.expectedAllocs, allocs)
		})
	}
}

// used only for testing - ensures that all pending messages and flushes have completed
func (ep *defaultEventProcessor) waitUntilInactive() {
	m := syncEventsMessage{replyCh: make(chan struct{})}
	ep.inboxCh <- m
	<-m.replyCh // Now we know that all events prior to this call have been processed
}

func createEventProcessorAndSender(config EventsConfiguration) (*defaultEventProcessor, *mockEventSender) {
	sender := newMockEventSender()
	config.EventSender = sender
	ep := NewDefaultEventProcessor(config)
	return ep.(*defaultEventProcessor), sender
}

func assertEventsReceived(t *testing.T, es *mockEventSender, matchers ...m.Matcher) {
	t.Helper()
	received := make([]json.RawMessage, 0, len(matchers))
	for range matchers {
		if event, ok := es.tryAwaitEvent(); ok {
			received = append(received, event)
		} else {
			require.Fail(t, "timed out waiting for analytics event(s)", "wanted %d event(s); got: %s",
				len(matchers), jsonhelpers.ToJSONString(received))
		}
	}
	// Use the ItemsInAnyOrder matcher because the exact ordering of events is not significant.
	m.In(t).Assert(received, m.ItemsInAnyOrder(matchers...))
}

func requireCreationDate(t *testing.T, eventData json.RawMessage) ldtime.UnixMillisecondTime {
	m.In(t).Require(eventData, m.JSONProperty("creationDate").Should(valueIsPositiveNonZeroInteger()))
	return ldtime.UnixMillisecondTime(ldvalue.Parse(eventData).GetByKey("creationDate").Float64Value())
}
