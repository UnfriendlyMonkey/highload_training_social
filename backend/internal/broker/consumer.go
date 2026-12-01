package broker

import (
	"context"
	"fmt"
	"net"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

// RunConsumer reconnects after failures and acknowledges only completed jobs.
func RunConsumer(ctx context.Context, url string, handle func(context.Context, []byte) error, report func(error)) {
	for ctx.Err() == nil {
		err := consume(ctx, url, handle)
		if ctx.Err() != nil {
			return
		}
		if report != nil {
			report(err)
		}
		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func consume(ctx context.Context, url string, handle func(context.Context, []byte) error) error {
	var socket net.Conn
	conn, err := amqp.DialConfig(url, amqp.Config{Dial: func(network, addr string) (net.Conn, error) {
		conn, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
			conn.Close()
			return nil, err
		}
		socket = conn
		return conn, nil
	}})
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer conn.Close()
	stopClose := context.AfterFunc(ctx, func() { _ = socket.Close() })
	defer stopClose()
	ch, err := conn.Channel()
	if err != nil {
		return err
	}
	defer ch.Close()
	if err := declareTopology(ch); err != nil {
		return err
	}
	if err := ch.Qos(1, 0, false); err != nil {
		return err
	}
	deliveries, err := ch.Consume(JobsQueue, "", false, false, false, false, nil)
	if err != nil {
		return err
	}
	if err := socket.SetDeadline(time.Time{}); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case msg, ok := <-deliveries:
			if !ok {
				return fmt.Errorf("consumer channel closed")
			}
			if err := handle(ctx, msg.Body); err != nil {
				if nackErr := msg.Nack(false, true); nackErr != nil {
					return fmt.Errorf("handle: %v; requeue: %w", err, nackErr)
				}
				return fmt.Errorf("handle message %s: %w", msg.MessageId, err)
			}
			if err := msg.Ack(false); err != nil {
				return fmt.Errorf("ack: %w", err)
			}
		}
	}
}
