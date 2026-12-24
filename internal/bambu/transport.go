package bambu

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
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
	Connect() error
	// Publish sends a payload to the request topic.
	Publish(payload any) error
	Close()
}

// mqttTransport is the shared paho-based implementation used by both modes.
type mqttTransport struct {
	broker    string
	clientID  string
	username  string
	password  string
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

func (t *mqttTransport) Connect() error {
	opts := mqtt.NewClientOptions().
		AddBroker(t.broker).
		SetClientID(t.clientID).
		SetUsername(t.username).
		SetPassword(t.password).
		SetTLSConfig(t.tlsConfig).
		SetAutoReconnect(true).
		SetConnectRetry(true).
		SetConnectTimeout(10 * time.Second).
		SetKeepAlive(30 * time.Second).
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
		})

	t.client = mqtt.NewClient(opts)

	// With ConnectRetry the token completes only on first success, so we do not
	// block here — the monitor reflects "disconnected" until OnConnect fires.
	t.client.Connect()
	return nil
}

func (t *mqttTransport) Publish(payload any) error {
	if t.client == nil || !t.client.IsConnected() {
		return fmt.Errorf("mqtt not connected")
	}

	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	token := t.client.Publish(t.requestTopic(), 0, false, b)
	token.Wait()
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

// newCloudTransport logs in to the Bambu cloud to obtain an access token and
// the MQTT username, then builds a transport pointed at the regional cloud
// broker. The resolved token is returned alongside so the caller can reuse it
// for other Bambu cloud REST calls (e.g. task detail lookup).
//
// NOTE: the cloud login flow (and especially accounts protected by an email/SMS
// verification code) needs verification against a real account; v1 supports the
// password-login happy path only.
func newCloudTransport(region, serial, username, password string, logger *zap.SugaredLogger) (*mqttTransport, string, error) {
	apiBase, _ := getCloudUrls(region)

	token, err := cloudLogin(apiBase, username, password)
	if err != nil {
		return nil, "", err
	}

	mqttUser, err := jwtUsername(token)
	if err != nil {
		return nil, "", fmt.Errorf("could not derive mqtt username from token: %w", err)
	}

	tr, err := newCloudTransportWithToken(region, serial, mqttUser, token, logger)
	return tr, token, err
}

func newCloudTransportWithToken(region, serial, user, token string, logger *zap.SugaredLogger) (*mqttTransport, error) {
	_, broker := getCloudUrls(region)

	return &mqttTransport{
		broker:    broker,
		clientID:  "v400_monitor-" + serial,
		username:  user,
		password:  token,
		tlsConfig: &tls.Config{}, // cloud broker uses a valid certificate
		serial:    serial,
		logger:    logger,
	}, nil
}
