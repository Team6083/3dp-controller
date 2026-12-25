package bambu

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/eclipse/paho.mqtt.golang/packets"
	"go.uber.org/zap"
)

// A connection that stays open but accepts no data must fail the publish and
// be reported as lost, rather than block forever.
func TestPublishTimesOutOnStuckConnection(t *testing.T) {
	old := writeTimeout
	writeTimeout = 200 * time.Millisecond
	defer func() { writeTimeout = old }()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		// Accept the connection and the subscription, then stop reading.
		if _, err := packets.ReadPacket(conn); err != nil {
			return
		}
		_ = packets.NewControlPacket(packets.Connack).Write(conn)
		p, err := packets.ReadPacket(conn)
		if err != nil {
			return
		}
		ack := packets.NewControlPacket(packets.Suback).(*packets.SubackPacket)
		ack.MessageID = p.Details().MessageID
		ack.ReturnCodes = []byte{0}
		_ = ack.Write(conn)
		<-stop
	}()

	connected, lost := make(chan struct{}, 1), make(chan struct{}, 1)
	tr := &mqttTransport{broker: "tcp://" + ln.Addr().String(), clientID: "test", serial: "SERIAL", logger: zap.NewNop().Sugar()}
	tr.SetHandlers(nil, func() { connected <- struct{}{} }, func(error) { lost <- struct{}{} })
	if err := tr.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer tr.Close()
	wait := func(c chan struct{}, what string) {
		t.Helper()
		select {
		case <-c:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: timed out", what)
		}
	}
	wait(connected, "connect")

	// Larger than the socket buffers, so that the write can't complete.
	result := make(chan error, 1)
	go func() { result <- tr.Publish(strings.Repeat("x", 32<<20)) }()
	select {
	case err := <-result:
		if err == nil {
			t.Error("publish succeeded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("publish is stuck")
	}
	wait(lost, "disconnect")
}
