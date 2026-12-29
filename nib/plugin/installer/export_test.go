package installer

import "context"

// SetDownloadSubscriptionObserverForTest installs an observer before Ensure is called.
func SetDownloadSubscriptionObserverForTest(store *CacheStore, observe func(context.Context, string)) {
	store.afterDownloadSubscribe = observe
}
