package installer

import "context"

// SetDownloadSubscriptionObserverForTest installs an observer before Ensure is called.
func SetDownloadSubscriptionObserverForTest(store *CacheStore, observe func(context.Context, string)) {
	store.afterDownloadSubscribe = observe
}

// SetAfterPublishRenameObserverForTest installs an observer invoked immediately
// after a verified binary is published under its final cache path.
func SetAfterPublishRenameObserverForTest(store *CacheStore, observe func(string)) {
	store.afterPublishRename = observe
}
