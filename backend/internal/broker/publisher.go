package broker

import (
	"context"
	"fmt"
	"net"
	"time"

	"github.com/UnfriendlyMonkey/hsn/internal/outbox"
	amqp "github.com/rabbitmq/amqp091-go"
)

type Publisher struct{ url string }

func NewPublisher(url string) *Publisher { return &Publisher{url: url} }

// Publish uses a fresh channel for each attempt, so failures trigger a clean
// reconnect and topology declaration on the next retry.
func (p *Publisher) Publish(ctx context.Context, event outbox.Event) error {
	if event.Type != PostCreatedRoutingKey {
		return fmt.Errorf("unsupported event type %q", event.Type)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, err := amqp.DialConfig(p.url, amqp.Config{Dial: func(network, addr string) (net.Conn, error) {
		conn, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		if deadline, ok := ctx.Deadline(); ok {
			if err := conn.SetDeadline(deadline); err != nil {
				conn.Close()
				return nil, err
			}
		}
		return conn, nil
	}})
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer conn.Close()
	ch, err := conn.Channel()
	if err != nil {
		return err
	}
	defer ch.Close()
	if err = declareTopology(ch); err != nil {
		return err
	}
	if err = ch.Confirm(false); err != nil {
		return fmt.Errorf("enable confirms: %w", err)
	}
	returns := ch.NotifyReturn(make(chan amqp.Return, 1))
	confirmation, err := ch.PublishWithDeferredConfirmWithContext(ctx, JobsExchange, PostCreatedRoutingKey, true, false, amqp.Publishing{
		ContentType: "application/json", DeliveryMode: amqp.Persistent, MessageId: event.ID.String(), Type: event.Type, Body: event.Payload,
	})
	if err != nil {
		return fmt.Errorf("publish: %w", err)
	}
	acked, err := confirmation.WaitContext(ctx)
	if err != nil {
		return fmt.Errorf("wait for confirmation: %w", err)
	}
	if !acked {
		return fmt.Errorf("broker did not confirm message")
	}
	select {
	case returned := <-returns:
		return fmt.Errorf("message returned: %s", returned.ReplyText)
	default:
		return nil
	}
}
