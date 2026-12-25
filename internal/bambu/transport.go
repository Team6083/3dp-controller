package bambu

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/eclipse/paho.mqtt.golang/packets"
	"go.uber.org/zap"
)

// transport abstracts the MQTT connection to a Bambu printer. Both the LAN and
// the Cloud modes speak the same report/command protocol on the same topics;
// they differ only in broker endpoint, credentials and TLS.
type transport interface {
	// SetHandlers registers callbacks. Must be called before Connect. onReport
	// receives both the typed envelope (used by the state machine) and the
	// raw payload bytes (used to merge the full wire-level report verbatim).
	SetHandlers(onReport func(env *ReportEnvelope, raw []byte), onConnect func(), onDisconnect func(error))
	// Connect starts the connection (non-blocking; reconnects automatically).
	Connect(ctx context.Context) error
	// Publish sends a payload to the request topic.
	Publish(payload any) error
	Close()
}

// writeTimeout limits how long a publish may take. Without it a connection that
// stays open but accepts no data blocks the caller indefinitely.
var writeTimeout = 5 * time.Second

// mqttTransport is the shared paho-based implementation used by both modes.
type mqttTransport struct {
	broker    string
	clientID  string
	username  string
	password  string
	account   *Account // cloud mode; replaces username and password
	tlsConfig *tls.Config
	serial    string
	logger    *zap.SugaredLogger

	onReport     func(env *ReportEnvelope, raw []byte)
	onConnect    func()
	onDisconnect func(error)

	client mqtt.Client
}

func (t *mqttTransport) reportTopic() string  { return "device/" + t.serial + "/report" }
func (t *mqttTransport) requestTopic() string { return "device/" + t.serial + "/request" }

func (t *mqttTransport) SetHandlers(onReport func(env *ReportEnvelope, raw []byte), onConnect func(), onDisconnect func(error)) {
	t.onReport = onReport
	t.onConnect = onConnect
	t.onDisconnect = onDisconnect
}

func (t *mqttTransport) Connect(ctx context.Context) error {
	// The token of the latest connection attempt, so that a refusal is held
	// against that one and not against a newer token.
	var usedToken atomic.Value
	usedToken.Store("")

	opts := mqtt.NewClientOptions().
		AddBroker(t.broker).
		SetClientID(t.clientID).
		// By default paho retries a refusal as MQTT 3.1 and then only reports how
		// that went, which can hide that the credentials were refused.
		SetProtocolVersion(4).
		SetUsername(t.username).
		SetPassword(t.password).
		SetTLSConfig(t.tlsConfig).
		SetAutoReconnect(true).
		SetMaxReconnectInterval(time.Minute).
		SetConnectRetry(true).
		SetConnectTimeout(10 * time.Second).
		SetKeepAlive(30 * time.Second).
		SetWriteTimeout(writeTimeout). // drops the connection, and so reconnects
		SetOnConnectHandler(func(c mqtt.Client) {
			token := c.Subscribe(t.reportTopic(), 0, func(_ mqtt.Client, msg mqtt.Message) {
				var env ReportEnvelope
				if err := json.Unmarshal(msg.Payload(), &env); err != nil {
					t.logger.Warnf("failed to parse report: %s", err)
					return
				}
				if t.onReport != nil {
					t.onReport(&env, msg.Payload())
				}
			})
			token.Wait()
			if err := token.Error(); err != nil {
				t.logger.Errorf("subscribe error: %s", err)
			} else if s, ok := token.(*mqtt.SubscribeToken); ok && s.Result()[t.reportTopic()] == 0x80 {
				t.logger.Errorf("the broker refused the subscription; check the serial")
			}
			if t.onConnect != nil {
				t.onConnect()
			}
		}).
		SetConnectionLostHandler(func(_ mqtt.Client, err error) {
			t.logger.Warnf("mqtt connection lost: %s", err)
			if t.onDisconnect != nil {
				t.onDisconnect(err)
			}
		}).
		// With ConnectRetry paho retries failed attempts silently, which would
		// hide e.g. an expired cloud token ("not Authorized").
		SetConnectionNotificationHandler(func(_ mqtt.Client, n mqtt.ConnectionNotification) {
			if failed, ok := n.(mqtt.ConnectionNotificationFailed); ok {
				t.logger.Errorf("mqtt connect failed: %s", failed.Reason)
				if t.account != nil && (errors.Is(failed.Reason, packets.ErrorRefusedNotAuthorised) ||
					errors.Is(failed.Reason, packets.ErrorRefusedBadUsernameOrPassword)) {
					t.account.Suspect(usedToken.Load().(string))
				}
			}
		})

	if t.account != nil {
		opts.SetCredentialsProvider(func() (string, string) {
			c, _ := t.account.Current()
			usedToken.Store(c.Token)
			return c.Username, c.Token
		})
	}

	t.client = mqtt.NewClient(opts)

	// With ConnectRetry the token completes only on first success, so we do not
	// block here — the monitor reflects "disconnected" until OnConnect fires.
	if t.account == nil {
		t.client.Connect()
		return nil
	}

	go func() {
		if t.account.Wait(ctx) == nil {
			t.client.Connect()
		}
	}()
	return nil
}

func (t *mqttTransport) Publish(payload any) error {
	// Not IsConnected: that is also true while reconnecting, when paho silently
	// drops QoS 0 messages.
	if t.client == nil || !t.client.IsConnectionOpen() {
		return fmt.Errorf("mqtt not connected")
	}

	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	token := t.client.Publish(t.requestTopic(), 0, false, b)
	// paho may leave the token open if the connection goes down meanwhile.
	if !token.WaitTimeout(2 * writeTimeout) {
		return fmt.Errorf("mqtt publish timed out")
	}
	return token.Error()
}

func (t *mqttTransport) Close() {
	if t.client != nil {
		t.client.Disconnect(250)
	}
}

// newLANTransport builds a transport for a printer on the local network.
// Username is the constant "bblp" and the password is the LAN Access Code; the
// printer presents a self-signed certificate so verification is skipped.
func newLANTransport(host, serial, accessCode string, logger *zap.SugaredLogger) *mqttTransport {
	return &mqttTransport{
		broker:    fmt.Sprintf("ssl://%s:8883", host),
		clientID:  "v400_monitor-" + serial,
		username:  "bblp",
		password:  accessCode,
		tlsConfig: &tls.Config{InsecureSkipVerify: true},
		serial:    serial,
		logger:    logger,
	}
}

func getCloudUrls(region string) (string, string) {
	apiBase := "https://api.bambulab.com"
	broker := "ssl://us.mqtt.bambulab.com:8883"
	if region == "cn" || region == "china" {
		apiBase = "https://api.bambulab.cn"
		broker = "ssl://cn.mqtt.bambulab.com:8883"
	}

	return apiBase, broker
}

// newCloudTransport builds a transport for the regional cloud broker, using
// whatever credentials the account currently has.
func newCloudTransport(account *Account, serial string, logger *zap.SugaredLogger) *mqttTransport {
	_, broker := getCloudUrls(account.cfg.Region)

	return &mqttTransport{
		broker:    broker,
		clientID:  "v400_monitor-" + serial,
		account:   account,
		tlsConfig: &tls.Config{}, // cloud broker uses a valid certificate
		serial:    serial,
		logger:    logger,
	}
}
