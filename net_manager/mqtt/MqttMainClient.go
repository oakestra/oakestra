package mqtt

import (
	"NetManager/logger"
	"crypto/tls"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
)

var initMqttClient sync.Once

type NetMqttClient struct {
	topics                 map[string]mqtt.MessageHandler
	clientID               string
	mainMqttClient         mqtt.Client
	brokerUrl              string
	brokerPort             string
	mqttCert               string
	mqttKey                string
	mqttWriteMutex         *sync.Mutex
	mqttTopicsMutex        *sync.RWMutex
	tableQueryRequestCache *TableQueryRequestCache
}

var netMqttClient NetMqttClient

func InitNetMqttClient(clientid string, brokerurl string, brokerport string, mqttcert string, mqttkey string) *NetMqttClient {
	initMqttClient.Do(func() {
		netMqttClient = NetMqttClient{
			topics:                 make(map[string]mqtt.MessageHandler),
			clientID:               clientid,
			mainMqttClient:         nil,
			brokerUrl:              brokerurl,
			brokerPort:             brokerport,
			mqttCert:               mqttcert,
			mqttKey:                mqttkey,
			mqttWriteMutex:         &sync.Mutex{},
			mqttTopicsMutex:        &sync.RWMutex{},
			tableQueryRequestCache: GetTableQueryRequestCacheInstance(),
		}

		var messageDefaultHandler mqtt.MessageHandler = func(client mqtt.Client, msg mqtt.Message) {
			log.Printf("DEBUG - Received message: %s from topic: %s\n", msg.Payload(), msg.Topic())
		}

		subscribeHandlerDispatcher := func(client mqtt.Client, msg mqtt.Message) {
			handlerlist := make([]mqtt.MessageHandler, 0)
			netMqttClient.mqttTopicsMutex.RLock()
			for key, handler := range netMqttClient.topics {
				if strings.Contains(msg.Topic(), key) {
					handlerlist = append(handlerlist, handler)
				}
			}
			netMqttClient.mqttTopicsMutex.RUnlock()
			for _, handler := range handlerlist {
				handler(client, msg)
			}
		}

		var connectHandler mqtt.OnConnectHandler = func(client mqtt.Client) {
			log.Println("Connected to the MQTT broker")

			topicsQosMap := make(map[string]byte)
			for key := range netMqttClient.topics {
				topicsQosMap[key] = 1
			}

			// subscribe to all the topics
			tqtoken := client.SubscribeMultiple(topicsQosMap, subscribeHandlerDispatcher)
			tqtoken.Wait()
			log.Printf("Subscribed to topics \n")
		}

		var connectLostHandler mqtt.ConnectionLostHandler = func(client mqtt.Client, err error) {
			logger.ErrorLogger().Printf("Connect lost: %v", err)
		}

		netMqttClient.topics[fmt.Sprintf("nodes/%s/net/tablequery/result", netMqttClient.clientID)] =
			netMqttClient.tableQueryRequestCache.TablequeryResultMqttHandler
		netMqttClient.topics[fmt.Sprintf("nodes/%s/net/subnetwork/result", netMqttClient.clientID)] =
			subnetworkAssignmentMqttHandler

		opts := mqtt.NewClientOptions()
		opts.AddBroker(fmt.Sprintf("tcp://%s:%s", netMqttClient.brokerUrl, netMqttClient.brokerPort))
		opts.SetClientID(clientid)
		opts.SetUsername("")
		opts.SetPassword("")
		opts.SetDefaultPublishHandler(messageDefaultHandler)
		opts.OnConnect = connectHandler
		opts.OnConnectionLost = connectLostHandler

		if netMqttClient.mqttCert != "" {
			logger.InfoLogger().Printf("MQTT - Configuring TLS")
			cert, err := tls.LoadX509KeyPair(netMqttClient.mqttCert, netMqttClient.mqttKey)
			logger.InfoLogger().Printf("Cert: %s, Key: %s", netMqttClient.mqttCert, netMqttClient.mqttKey)
			if err != nil {
				logger.ErrorLogger().Printf("Error loading certificate: %v", err)
			}
			opts.SetTLSConfig(&tls.Config{
				Certificates: []tls.Certificate{cert},
			})
			opts.AddBroker(fmt.Sprintf("tls://%s:%s", netMqttClient.brokerUrl, netMqttClient.brokerPort))
		}

		netMqttClient.runMqttClient(opts)
	})
	return &netMqttClient
}

func GetNetMqttClient() *NetMqttClient {
	return &netMqttClient
}

func (netmqtt *NetMqttClient) runMqttClient(opts *mqtt.ClientOptions) {
	netmqtt.mainMqttClient = mqtt.NewClient(opts)
	if token := netmqtt.mainMqttClient.Connect(); token.Wait() && token.Error() != nil {
		panic(token.Error())
	}
}

const publishTimeout = 5 * time.Second

func (netmqtt *NetMqttClient) publish(topic, payload string) mqtt.Token {
	netmqtt.mqttWriteMutex.Lock()
	defer netmqtt.mqttWriteMutex.Unlock()
	logger.DebugLogger().Printf("MQTT - publish to - %s - the payload - %s", topic, payload)
	return netmqtt.mainMqttClient.Publish(fmt.Sprintf("nodes/%s/net/%s", netmqtt.clientID, topic), 1, false, payload)
}

func (netmqtt *NetMqttClient) PublishToBroker(topic string, payload string) error {
	token := netmqtt.publish(topic, payload)
	if token.WaitTimeout(publishTimeout) && token.Error() != nil {
		log.Printf("ERROR: MQTT PUBLISH: %s", token.Error())
	}
	return nil
}

// publishWithAck lets the attachment API fail rather than report an
// unpublished deployment as successful. Legacy publishers keep their behavior.
func (netmqtt *NetMqttClient) publishWithAck(topic, payload string) error {
	token := netmqtt.publish(topic, payload)
	if !token.WaitTimeout(publishTimeout) {
		return fmt.Errorf("MQTT publish to %s: timed out waiting for acknowledgement", topic)
	}
	if err := token.Error(); err != nil {
		return fmt.Errorf("MQTT publish to %s: %w", topic, err)
	}
	return nil
}

func (netmqtt *NetMqttClient) RegisterTopic(topic string, handler mqtt.MessageHandler) {
	netmqtt.mqttTopicsMutex.Lock()
	defer netmqtt.mqttTopicsMutex.Unlock()
	netmqtt.topics[topic] = handler // adding the topic to the global topic list to be handled in case of disconnection
	tqtoken := netmqtt.mainMqttClient.Subscribe(topic, 1, handler)
	tqtoken.WaitTimeout(publishTimeout)
}

func (netmqtt *NetMqttClient) DeRegisterTopic(topic string) {
	netmqtt.mqttTopicsMutex.Lock()
	defer netmqtt.mqttTopicsMutex.Unlock()
	netmqtt.mainMqttClient.Unsubscribe(topic)
	delete(netmqtt.topics, topic) // removing topic from the topic list in case of disconnection
}
