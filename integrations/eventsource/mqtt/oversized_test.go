package mqtt

import (
	"context"
	"net"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/eclipse/paho.mqtt.golang/packets"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"

	"github.com/fastbean-au/hippocampus/integrations/eventsource/bridge"
)

// oversizedLength is the Remaining Length the fake broker claims for its PUBLISH: far over the cap,
// and large enough that reading it would show plainly in the allocation count.
const oversizedLength = 200 << 20

// oversizeBroker is a minimal MQTT 3.1.1 broker that answers CONNECT and SUBSCRIBE and then, on
// every connection, sends the fixed header of a QoS 1 PUBLISH claiming oversizedLength bytes - and
// nothing after it. That is what a persistent session redelivering an unacked oversized message
// looks like from the client. A client that tried to read the packet would allocate the body and
// block on the bytes that never come; one that honours its cap drops the connection instead.
type oversizeBroker struct {
	listener net.Listener

	mu       sync.Mutex
	connects []time.Time
}

func newOversizeBroker(t *testing.T) *oversizeBroker {
	t.Helper()

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %s", err)
	}

	b := &oversizeBroker{listener: l}

	t.Cleanup(func() { _ = l.Close() })

	go b.serve()

	return b
}

func (b *oversizeBroker) url() string {
	return "tcp://" + b.listener.Addr().String()
}

func (b *oversizeBroker) serve() {
	for {
		conn, err := b.listener.Accept()
		if err != nil {
			return
		}

		go b.handle(conn)
	}
}

func (b *oversizeBroker) handle(conn net.Conn) {
	defer func() { _ = conn.Close() }()

	for {
		cp, err := packets.ReadPacket(conn)
		if err != nil {
			return
		}

		switch p := cp.(type) {

		case *packets.ConnectPacket:
			b.mu.Lock()
			b.connects = append(b.connects, time.Now())
			b.mu.Unlock()

			ack := packets.NewControlPacket(packets.Connack).(*packets.ConnackPacket)
			if err := ack.Write(conn); err != nil {
				return
			}

		case *packets.SubscribePacket:
			ack := packets.NewControlPacket(packets.Suback).(*packets.SubackPacket)
			ack.MessageID = p.MessageID
			ack.ReturnCodes = []byte{1}

			if err := ack.Write(conn); err != nil {
				return
			}

			if _, err := conn.Write(publishHeader(oversizedLength)); err != nil {
				return
			}

		case *packets.PingreqPacket:
			if err := packets.NewControlPacket(packets.Pingresp).Write(conn); err != nil {
				return
			}

		}
	}
}

// connectTimes returns a copy of when each CONNECT arrived.
func (b *oversizeBroker) connectTimes() []time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()

	return append([]time.Time(nil), b.connects...)
}

// publishHeader encodes a QoS 1 PUBLISH fixed header with the given Remaining Length.
func publishHeader(remaining int) []byte {
	out := []byte{0x32}

	for {
		digit := byte(remaining % 128)
		remaining /= 128

		if remaining > 0 {
			digit |= 0x80
		}

		out = append(out, digit)

		if remaining == 0 {
			break
		}
	}

	return out
}

// TestRun_OversizedPacketIsRefusedNotReadOrLooped is TODO-3 item 211: a packet over MaxPacketBytes
// must be refused from its header - never allocated - and its redelivery on every reconnect must not
// become a hot loop. paho drops the connection on the oversized header; the broker re-sends it on
// each reconnect, as a persistent QoS 1 session would; and paho's back-to-back-loss backoff spaces
// the reconnects out.
func TestRun_OversizedPacketIsRefusedNotReadOrLooped(t *testing.T) {
	hook := logtest.NewGlobal()
	t.Cleanup(hook.Reset)

	broker := newOversizeBroker(t)

	store := bridge.NewStore(okStorer{}, bridge.NewDefaultTransformer(bridge.TransformConfig{}), 0, "mqtt")

	b := New(Config{
		Broker:         broker.url(),
		Topic:          "sensors/#",
		ClientID:       "hippo-oversize-test",
		QoS:            1,
		MaxPacketBytes: 1024,
	}, store)

	var before runtime.MemStats

	runtime.ReadMemStats(&before)

	ctx, cancel := context.WithCancel(context.Background())

	runErr := make(chan error, 1)

	go func() { runErr <- b.Run(ctx) }()

	// Three connects: the first, an immediate reconnect (paho skips the sleep on the first loss),
	// and one after the backoff has started.
	deadline := time.Now().Add(10 * time.Second)

	for len(broker.connectTimes()) < 3 {
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("expected the bridge to reconnect after each refused packet, saw %d connects", len(broker.connectTimes()))
		}

		time.Sleep(20 * time.Millisecond)
	}

	cancel()

	if err := <-runErr; err != nil {
		t.Errorf("Run returned %v", err)
	}

	var after runtime.MemStats

	runtime.ReadMemStats(&after)

	if allocated := after.TotalAlloc - before.TotalAlloc; allocated >= oversizedLength {
		t.Errorf("the oversized packet looks to have been allocated: %d bytes during the run", allocated)
	}

	connects := broker.connectTimes()

	if gap := connects[2].Sub(connects[1]); gap < 500*time.Millisecond {
		t.Errorf("redelivery reconnected after %s; expected paho's backoff to space it out", gap)
	}

	refused := 0

	for _, entry := range hook.AllEntries() {
		if entry.Level == log.ErrorLevel && entry.Data["max_packet_bytes"] == uint32(1024) {
			refused++
		}
	}

	if refused < 2 {
		t.Errorf("expected each refused packet to be logged at Error, got %d", refused)
	}
}
