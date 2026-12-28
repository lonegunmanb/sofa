package client

import (
	"context"
)

// ListEvents returns one cursor page from the event journal.
func (c *Client) ListEvents(ctx context.Context, filter EventFilter) (*EventPage, error) {
	return nil, nil
}

// StreamEvents streams journal events and retention gaps.
func (c *Client) StreamEvents(ctx context.Context, filter EventFilter, onEvent func(JournalEvent) error, onGap func(EventGap) error) error {
	return nil
}
