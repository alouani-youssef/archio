package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
)

const (
	// Exchange is the durable topic exchange all archio events are published to.
	Exchange = "archio.events"
	// ObjectVersionCreated is the routing key for new object versions.
	ObjectVersionCreated = "object.version.created"
)

// Publisher publishes domain events.
type Publisher interface {
	Publish(ctx context.Context, routingKey string, payload any) error
}

// ObjectVersionCreatedEvent is the payload for ObjectVersionCreated.
type ObjectVersionCreatedEvent struct {
	VersionID      uuid.UUID `json:"versionId"`
	ObjectKey      string    `json:"objectKey"`
	BucketID       int       `json:"bucketId"`
	BucketName     string    `json:"bucketName"`
	GroupID        uuid.UUID `json:"groupId"`
	Size           int64     `json:"size"`
	ChecksumSHA256 string    `json:"checksumSha256"`
	ContentType    string    `json:"contentType"`
	CreatedAt      time.Time `json:"createdAt"`
}

// AMQPPublisher publishes JSON events over a dedicated AMQP channel.
type AMQPPublisher struct {
	// sem is a 1-slot semaphore serializing channel use (AMQP channels are not
	// goroutine-safe) while letting waiters honor context cancellation.
	sem     chan struct{}
	channel *amqp.Channel
}

// NewPublisher opens a dedicated channel and declares topo.
func NewPublisher(b *Broker, topo Topology) (*AMQPPublisher, error) {
	if b == nil || b.Connection() == nil {
		return nil, errors.New("broker is not open")
	}
	channel, err := b.Connection().Channel()
	if err != nil {
		return nil, fmt.Errorf("open publisher channel: %w", err)
	}
	if err := topo.Declare(channel); err != nil {
		_ = channel.Close()
		return nil, err
	}
	return &AMQPPublisher{sem: make(chan struct{}, 1), channel: channel}, nil
}

// Publish marshals payload as JSON and publishes it persistently.
func (p *AMQPPublisher) Publish(ctx context.Context, routingKey string, payload any) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("publish %q: %w", routingKey, err)
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal event: %w", err)
	}
	select {
	case p.sem <- struct{}{}:
		defer func() { <-p.sem }()
	case <-ctx.Done():
		return fmt.Errorf("publish %q: %w", routingKey, ctx.Err())
	}
	if err := p.channel.PublishWithContext(ctx, Exchange, routingKey, false, false, amqp.Publishing{
		ContentType:  "application/json",
		DeliveryMode: amqp.Persistent,
		Timestamp:    time.Now().UTC(),
		Body:         body,
	}); err != nil {
		return fmt.Errorf("publish %q: %w", routingKey, err)
	}
	return nil
}

// Close closes the publisher channel.
func (p *AMQPPublisher) Close() error {
	p.sem <- struct{}{}
	defer func() { <-p.sem }()
	return p.channel.Close()
}

// NoopPublisher discards events; for tests.
type NoopPublisher struct{}

// Publish implements Publisher.
func (NoopPublisher) Publish(context.Context, string, any) error { return nil }

// confirmPublisher publishes on a channel in confirm mode and waits for the
// broker's ack, so a message counts as published only once RabbitMQ has it.
// It is safe for concurrent use.
type confirmPublisher struct {
	sem     chan struct{}
	channel *amqp.Channel
}

func newConfirmPublisher(conn *amqp.Connection) (*confirmPublisher, error) {
	if conn == nil {
		return nil, errors.New("broker is not open")
	}
	channel, err := conn.Channel()
	if err != nil {
		return nil, fmt.Errorf("open confirm channel: %w", err)
	}
	if err := channel.Confirm(false); err != nil {
		_ = channel.Close()
		return nil, fmt.Errorf("enable publisher confirms: %w", err)
	}
	return &confirmPublisher{sem: make(chan struct{}, 1), channel: channel}, nil
}

// Publish sends body persistently and waits for the broker to confirm it. A
// nack, an unroutable exchange or a closed channel is an error.
func (p *confirmPublisher) Publish(ctx context.Context, exchange, key string, headers amqp.Table, body []byte) error {
	select {
	case p.sem <- struct{}{}:
	case <-ctx.Done():
		return fmt.Errorf("publish %q: %w", key, ctx.Err())
	}
	confirm, err := p.channel.PublishWithDeferredConfirmWithContext(ctx, exchange, key, false, false, amqp.Publishing{
		ContentType:  "application/json",
		DeliveryMode: amqp.Persistent,
		Timestamp:    time.Now().UTC(),
		Headers:      headers,
		Body:         body,
	})
	<-p.sem
	if err != nil {
		return fmt.Errorf("publish %q: %w", key, err)
	}
	acked, err := confirm.WaitContext(ctx)
	if err != nil {
		return fmt.Errorf("confirm %q: %w", key, err)
	}
	if !acked {
		return fmt.Errorf("publish %q: broker nacked the message", key)
	}
	return nil
}

// Close closes the confirm channel.
func (p *confirmPublisher) Close() error {
	if p == nil || p.channel == nil || p.channel.IsClosed() {
		return nil
	}
	return p.channel.Close()
}
