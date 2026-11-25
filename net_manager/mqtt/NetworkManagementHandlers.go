package mqtt

import (
	"encoding/json"
	"log"
	"net"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
)

var subnetworkResponseChannel chan mqttSubnetworkResponse

type mqttSubnetworkResponse struct {
	Address    string `json:"address"`
	Address_v6 string `json:"addressv6"`
}
type mqttSubnetworkRequest struct {
	METHOD string `json:"METHOD"`
}
type mqttDeployNotification struct {
	Appname        string `json:"appname"`
	Status         string `json:"status"`
	Instancenumber int    `json:"instance_number"`
	Nsip           string `json:"nsip"`
	Nsipv6         string `json:"nsipv6"`
	Hostport       string `json:"host_port"`
	Hostip         string `json:"host_ip"`
}

func subnetworkAssignmentMqttHandler(_ mqtt.Client, msg mqtt.Message) {
	responseStruct := mqttSubnetworkResponse{}
	err := json.Unmarshal(msg.Payload(), &responseStruct)
	if err != nil {
		log.Println("ERROR - Invalid subnetwork response")
		subnetworkResponseChannel <- mqttSubnetworkResponse{}
		return
	}
	subnetworkResponseChannel <- responseStruct
}

/*Request a subnetwork to the cluster using the mqtt broker*/
func RequestSubnetworkMqttBlocking() (mqttSubnetworkResponse, error) {
	subnetworkResponseChannel = make(chan mqttSubnetworkResponse, 1)

	request := mqttSubnetworkRequest{METHOD: "GET"}
	jsonreq, _ := json.Marshal(request)
	go func() {
		_ = GetNetMqttClient().PublishToBroker("subnet", string(jsonreq))
	}()

	// waiting for maximum 10 seconds the mqtt handler to receive a response. Otherwise, fail the subnetwork request.
	select {
	case result := <-subnetworkResponseChannel:
		if result.Address != "" || result.Address_v6 != "" {
			return result, nil
		}
	case <-time.After(10 * time.Second):
		log.Printf("TIMEOUT - Table query without response, quitting goroutine")
	}

	return mqttSubnetworkResponse{}, net.UnknownNetworkError("Invalid Subnetwork received")
}

// NotifyDeploymentStatus sends the deployment announcement. Set requireAck to
// surface a broker error or an acknowledgement timeout to the caller.
func NotifyDeploymentStatus(appname string, status string, instance int, nsip string, nsipv6 string, hostip string, hostport string, requireAck bool) error {
	request := mqttDeployNotification{
		Appname:        appname,
		Status:         status,
		Instancenumber: instance,
		Nsip:           nsip,
		Nsipv6:         nsipv6,
		Hostip:         hostip,
		Hostport:       hostport,
	}
	jsonreq, _ := json.Marshal(request)
	client := GetNetMqttClient()
	if requireAck {
		return client.publishWithAck("service/deployed", string(jsonreq))
	}
	return client.PublishToBroker("service/deployed", string(jsonreq))
}

// NotifyAddressChange updates cluster about new node adress
func NotifyAddressChange(appname string, instance int, hostip string, hostport string) error {
	request := mqttDeployNotification{
		Appname:        appname,
		Instancenumber: instance,
		Hostip:         hostip,
		Hostport:       hostport,
	}
	jsonreq, _ := json.Marshal(request)
	return GetNetMqttClient().PublishToBroker("service/address-changed", string(jsonreq))
}
