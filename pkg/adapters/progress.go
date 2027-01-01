package adapters

import "context"

const maxWaitingProgress = 4096

type progressReport struct {
	kind    string
	payload any
	last    bool
}

func reportInBackground(order context.Context, emit func(string, any) error) (report func(string, any) error, allReported func()) {
	if emit == nil {
		return nil, func() {}
	}
	waiting, stored := make(chan progressReport, maxWaitingProgress), make(chan struct{})
	go func() {
		defer close(stored)
		for next := <-waiting; !next.last; next = <-waiting {
			if order.Err() == nil {
				_ = emit(next.kind, next.payload)
			}
		}
	}()
	report = func(kind string, payload any) error {
		select {
		case waiting <- progressReport{kind: kind, payload: payload}:
		default:
		}
		return nil
	}
	return report, func() {
		waiting <- progressReport{last: true}
		<-stored
	}
}
