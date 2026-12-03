package main

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/sirupsen/logrus"
)

// webhookMetricValue reads the current value of a webhook gauge or counter.
func webhookMetricValue(t *testing.T, metric prometheus.Metric) float64 {
	t.Helper()
	var value dto.Metric
	if err := metric.Write(&value); err != nil {
		t.Fatalf("reading webhook metric: %v", err)
	}
	if value.GetCounter() != nil {
		return value.GetCounter().GetValue()
	}
	return value.GetGauge().GetValue()
}

// blockingAcknowledgementHandler stays active until unblock is closed.
type blockingAcknowledgementHandler struct {
	unblock <-chan struct{}
	runs    int
}

// run waits for release, then records that the handler returned.
func (h *blockingAcknowledgementHandler) run() {
	<-h.unblock
	h.runs++
}

// TestDispatchAcknowledgement checks the lifetime and metrics of a dedicated slot.
func TestDispatchAcknowledgement(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout bool
	}{
		{name: "normal completion releases the slot"},
		{name: "timeout retains the slot until the handler returns", timeout: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const executionTimeout = time.Minute
				dispatcher := newHandlerDispatcher(1, 1, 5*time.Minute, executionTimeout)
				logger := logrus.NewEntry(logrus.StandardLogger())
				unblock := make(chan struct{})
				handler := &blockingAcknowledgementHandler{unblock: unblock}
				inFlight := webhookMetricValue(t, concurrentHandlersInFlight)
				queued := webhookMetricValue(t, queuedHandlers)
				wantTimeouts := webhookMetricValue(t, timedOutHandlers)

				go dispatcher.dispatchAcknowledgement(logger, handler.run)
				synctest.Wait()
				if slots := len(dispatcher.acknowledgementSlots); slots != 1 {
					t.Errorf("occupied acknowledgement slots = %d, want 1", slots)
				}
				if got := webhookMetricValue(t, concurrentHandlersInFlight); got != inFlight+1 {
					t.Errorf("in-flight handlers while running = %v, want %v", got, inFlight+1)
				}
				if tc.timeout {
					<-time.After(executionTimeout + time.Nanosecond)
					synctest.Wait()
					wantTimeouts++
					if got := webhookMetricValue(t, timedOutHandlers); got != wantTimeouts {
						t.Errorf("timeouts before handler return = %v, want %v", got, wantTimeouts)
					}
					if slots := len(dispatcher.acknowledgementSlots); slots != 1 || handler.runs != 0 {
						t.Errorf("after timeout, got %d occupied slots and %d completed runs, want 1 occupied slot and no completed runs", slots, handler.runs)
					}
					if got := webhookMetricValue(t, concurrentHandlersInFlight); got != inFlight+1 {
						t.Errorf("in-flight handlers after timeout = %v, want %v", got, inFlight+1)
					}
				}

				close(unblock)
				synctest.Wait()
				if slots := len(dispatcher.acknowledgementSlots); slots != 0 || handler.runs != 1 {
					t.Errorf("after return, got %d occupied slots and %d completed runs, want no occupied slots and 1 completed run", slots, handler.runs)
				}
				if got := webhookMetricValue(t, concurrentHandlersInFlight); got != inFlight {
					t.Errorf("in-flight handlers after return = %v, want %v", got, inFlight)
				}
				if got := webhookMetricValue(t, timedOutHandlers); got != wantTimeouts {
					t.Errorf("timeouts after handler return = %v, want %v", got, wantTimeouts)
				}
				if got := webhookMetricValue(t, queuedHandlers); got != queued {
					t.Errorf("queued handlers = %v, want %v", got, queued)
				}
			})
		})
	}
}
