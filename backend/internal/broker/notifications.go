package broker

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
)

// NotificationHub owns one exclusive queue per process and binds only users
// with active local subscriptions. Connections are closed on broker failure;
// clients reconnect and register again with a fresh queue.
type NotificationHub struct {
	url     string
	mu      sync.Mutex
	conn    *amqp.Connection
	channel *amqp.Channel
	socket  net.Conn
	queue   string
	users   map[uuid.UUID]map[*Subscription]struct{}
	closed  bool
}

type Subscription struct {
	hub      *NotificationHub
	user     uuid.UUID
	messages chan []byte
	done     chan struct{}
	once     sync.Once
}

func NewNotificationHub(url string) *NotificationHub {
	return &NotificationHub{url: url, users: make(map[uuid.UUID]map[*Subscription]struct{})}
}

func (s *Subscription) Messages() <-chan []byte { return s.messages }
func (s *Subscription) Done() <-chan struct{}   { return s.done }
func (s *Subscription) stop()                   { s.once.Do(func() { close(s.done) }) }
func (s *Subscription) Close()                  { s.hub.unsubscribe(s) }

func (h *NotificationHub) Subscribe(ctx context.Context, user uuid.UUID) (*Subscription, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, errors.New("notification hub is closed")
	}
	if h.conn == nil || h.conn.IsClosed() || h.channel.IsClosed() {
		h.resetLocked()
		if err := h.connectLocked(ctx); err != nil {
			return nil, err
		}
	}
	if len(h.users[user]) == 0 {
		if err := h.changeBindingLocked(user, true); err != nil {
			h.resetLocked()
			return nil, fmt.Errorf("bind notification queue: %w", err)
		}
	}
	s := &Subscription{hub: h, user: user, messages: make(chan []byte, 64), done: make(chan struct{})}
	if h.users[user] == nil {
		h.users[user] = make(map[*Subscription]struct{})
	}
	h.users[user][s] = struct{}{}
	return s, nil
}

func (h *NotificationHub) connectLocked(ctx context.Context) error {
	var socket net.Conn
	conn, err := amqp.DialConfig(h.url, amqp.Config{Dial: func(network, addr string) (net.Conn, error) {
		c, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		if err = c.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
			c.Close()
			return nil, err
		}
		socket = c
		return c, nil
	}})
	if err != nil {
		return fmt.Errorf("connect to RabbitMQ: %w", err)
	}
	ch, err := conn.Channel()
	if err != nil {
		conn.Close()
		return err
	}
	if err = ch.ExchangeDeclare(NotificationsExchange, "direct", true, false, false, false, nil); err != nil {
		conn.Close()
		return err
	}
	q, err := ch.QueueDeclare("", false, true, true, false, nil)
	if err != nil {
		conn.Close()
		return err
	}
	deliveries, err := ch.Consume(q.Name, "", true, true, false, false, nil)
	if err != nil {
		conn.Close()
		return err
	}
	if err = socket.SetDeadline(time.Time{}); err != nil {
		conn.Close()
		return err
	}
	h.conn, h.channel, h.socket, h.queue = conn, ch, socket, q.Name
	go h.receive(conn, deliveries)
	return nil
}

func (h *NotificationHub) receive(conn *amqp.Connection, deliveries <-chan amqp.Delivery) {
	for message := range deliveries {
		user, err := uuid.Parse(message.RoutingKey)
		if err != nil {
			continue
		}
		h.mu.Lock()
		if h.conn == conn {
			for sub := range h.users[user] {
				select {
				case sub.messages <- message.Body:
				default:
					sub.stop() // disconnect slow clients instead of blocking the node
				}
			}
		}
		h.mu.Unlock()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.conn == conn {
		h.resetLocked()
	}
}

func (h *NotificationHub) unsubscribe(s *Subscription) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s.stop()
	users := h.users[s.user]
	if _, exists := users[s]; !exists {
		return
	}
	delete(users, s)
	if len(users) != 0 {
		return
	}
	delete(h.users, s.user)
	if h.channel != nil {
		if err := h.changeBindingLocked(s.user, false); err != nil {
			h.resetLocked()
		}
	}
}

// Binding calls use a deadline so an unresponsive broker cannot indefinitely
// block registrations, disconnects, and shutdown behind the hub mutex.
func (h *NotificationHub) changeBindingLocked(user uuid.UUID, bind bool) error {
	if err := h.socket.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return err
	}
	var err error
	if bind {
		err = h.channel.QueueBind(h.queue, user.String(), NotificationsExchange, false, nil)
	} else {
		err = h.channel.QueueUnbind(h.queue, user.String(), NotificationsExchange, nil)
	}
	if clearErr := h.socket.SetDeadline(time.Time{}); err == nil {
		err = clearErr
	}
	return err
}

func (h *NotificationHub) resetLocked() {
	for _, subs := range h.users {
		for sub := range subs {
			sub.stop()
		}
	}
	clear(h.users)
	if h.socket != nil {
		_ = h.socket.Close()
	}
	h.conn, h.channel, h.socket, h.queue = nil, nil, nil, ""
}

func (h *NotificationHub) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closed = true
	h.resetLocked()
}
