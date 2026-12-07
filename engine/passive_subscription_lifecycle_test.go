package engine

import (
	"sync"
	"testing"
	"time"
)

func TestPassiveSubscriptionConcurrentShutdown(t *testing.T) {
	for _, closeReconstructor := range []bool{false, true} {
		name := "subscription"
		if closeReconstructor {
			name = "reconstructor"
		}
		t.Run(name, func(t *testing.T) {
			for range 100 {
				reconstructor := newPassiveTransactionReconstructorCore(DefaultConfig())
				const publications = 16
				subscription, err := reconstructor.Subscribe("shutdown", PassiveSubscriberCritical, publications+2)
				if err != nil {
					t.Fatal(err)
				}
				queued := PassiveClassifiedEvent{Kind: PassiveClassifiedEventDiscontinuity, DiscontinuityReason: PassiveDiscontinuityConnected}
				reconstructor.publish(queued)

				publishing := make(chan struct{})
				done := make(chan struct{})
				go func() {
					defer close(done)
					close(publishing)
					for range publications {
						reconstructor.publish(PassiveClassifiedEvent{Kind: PassiveClassifiedEventDiscontinuity, DiscontinuityReason: PassiveDiscontinuityDisconnected})
					}
				}()
				<-publishing
				if closeReconstructor {
					if err := reconstructor.Close(); err != nil {
						t.Fatal(err)
					}
				} else {
					subscription.Close()
				}
				<-done

				first, ok := <-subscription.Events()
				if !ok || first.DiscontinuityReason != queued.DiscontinuityReason {
					t.Fatalf("first event = %q, open = %t; want queued event", first.DiscontinuityReason, ok)
				}
				var sawShutdown bool
				for event := range subscription.Events() {
					sawShutdown = sawShutdown || event.DiscontinuityReason == PassiveDiscontinuityShutdown
				}
				if sawShutdown != closeReconstructor {
					t.Fatalf("received shutdown discontinuity = %t; want %t", sawShutdown, closeReconstructor)
				}
				if got := reconstructor.Snapshot().FanoutOverflowTotal; len(got) != 0 {
					t.Fatalf("overflow counts = %v; want none", got)
				}
				subscription.Close()
			}
		})
	}
}

func TestPassiveSubscriptionConcurrentCriticalOverflow(t *testing.T) {
	for range 100 {
		reconstructor := newPassiveTransactionReconstructorCore(DefaultConfig())
		subscription, err := reconstructor.Subscribe("overflow", PassiveSubscriberCritical, 1)
		if err != nil {
			t.Fatal(err)
		}
		reconstructor.publish(PassiveClassifiedEvent{Kind: PassiveClassifiedEventDiscontinuity, DiscontinuityReason: PassiveDiscontinuityConnected})

		firstAt, secondAt := time.Unix(1, 0), time.Unix(2, 0)
		start := make(chan struct{})
		var publishers sync.WaitGroup
		for _, observedAt := range []time.Time{firstAt, secondAt} {
			publishers.Add(1)
			go func() {
				defer publishers.Done()
				<-start
				reconstructor.publish(PassiveClassifiedEvent{Kind: PassiveClassifiedEventDiscontinuity, ObservedAt: observedAt})
			}()
		}
		close(start)
		publishers.Wait()

		fault, ok := <-subscription.Events()
		if !ok || fault.Kind != PassiveClassifiedEventDiscontinuity ||
			fault.DiscontinuityReason != PassiveDiscontinuityCriticalSubscriberFault || fault.Subscriber != "overflow" {
			t.Fatalf("received event %+v, open = %t; want overflow discontinuity", fault, ok)
		}
		if !fault.ObservedAt.Equal(firstAt) && !fault.ObservedAt.Equal(secondAt) {
			t.Fatalf("overflow timestamp = %v; want one of the concurrent publication timestamps", fault.ObservedAt)
		}
		select {
		case event, ok := <-subscription.Events():
			if ok {
				t.Fatalf("received extra event after overflow: %+v", event)
			}
		default:
			t.Fatal("subscription stayed open after critical overflow")
		}
		subscription.Close()
		if got := reconstructor.Snapshot().FanoutOverflowTotal["debug_summary"]; got != 1 {
			t.Fatalf("overflow count = %d; want 1", got)
		}
	}
}
