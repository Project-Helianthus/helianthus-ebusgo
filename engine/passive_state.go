package engine

import "time"

type passiveStateNotification struct {
	at       time.Time
	state    string
	callback func(time.Time, string)
}

// PassiveState refreshes and returns the passive observation state at the
// current time, including the outcome of an elapsed warm-up deadline.
func (store *BusObservabilityStore) PassiveState() string {
	if store == nil {
		return "unavailable"
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	store.refreshPassiveStateLocked(store.now(), store.reconstructorSnapshotLocked().TapStatus)
	return store.passive.state
}

// SetPassiveStateCallback sets the callback for future passive state changes.
// Callbacks run asynchronously in transition order, outside the store lock.
// Passing nil stops collecting notifications for subsequent changes.
func (store *BusObservabilityStore) SetPassiveStateCallback(callback func(at time.Time, state string)) {
	if store == nil {
		return
	}
	store.mu.Lock()
	store.passiveStateCallback = callback
	store.mu.Unlock()
}

func (store *BusObservabilityStore) queuePassiveStateNotificationLocked(at time.Time, state string) {
	if store.passiveStateCallback == nil {
		return
	}
	store.passiveStateNotifications = append(store.passiveStateNotifications, passiveStateNotification{
		at:       at,
		state:    state,
		callback: store.passiveStateCallback,
	})
	if !store.deliveringPassiveState {
		store.deliveringPassiveState = true
		go store.deliverPassiveStateNotifications()
	}
}

func (store *BusObservabilityStore) deliverPassiveStateNotifications() {
	for {
		store.mu.Lock()
		pending := store.passiveStateNotifications
		store.passiveStateNotifications = nil
		if len(pending) == 0 {
			store.deliveringPassiveState = false
			store.mu.Unlock()
			return
		}
		store.mu.Unlock()

		for _, notification := range pending {
			notification.callback(notification.at, notification.state)
		}
	}
}
