package microservice

import (
	"bufio"
	"fmt"
	"net"
	crypto "networking/tcp/internal/crypto"
	"networking/tcp/internal/logger"
	"networking/tcp/internal/protocol"
	"networking/tcp/internal/utils"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var log logger.Loggers = logger.NewLoggers(
	logger.WithConsole(os.Stdout, os.Stderr),
	logger.WithBaseOptions(
		logger.PrefixField("service"),
		logger.FormatField(logger.BASE_PREFIX),
	),
)

type Microservice struct {
	//TODO?: maybe later change this to Connection or list of them
	RW        *bufio.ReadWriter
	LbConn    *protocol.Connection
	agentConn *protocol.Connection

	listener net.Listener

	Service Service
	Type    string

	currentLoad utils.Counter

	heartBeatTimer uint8
}

func NewMicroservice(listenerPort string, heartbeat uint8) (*Microservice, error) {
	listen, err := net.Listen("tcp", listenerPort)
	if err != nil {
		return nil, err
	}

	return &Microservice{
		RW:             nil,
		listener:       listen,
		Service:        nil,
		heartBeatTimer: heartbeat,
	}, nil
}

func (ms *Microservice) Start(serviceType string) {
	serviceType = strings.ToLower(serviceType)

	if ms.Service == nil {
		log["console"].Error("Unknow service %v\nMicroservice Service field has to be set in main", serviceType)
		return
	}
	ms.Type = serviceType

	log["console"].Info("service %s started on %s\n", ms.Type, ms.listener.Addr())

	ms.acceptConnections()
}

func (ms *Microservice) acceptConnections() {
	for {
		nc, err := ms.listener.Accept()
		if err != nil {
			log["console"].Error("accepting connection error %v", err)
			return
		}

		log["console"].Info("accepted new connection")

		go ms.handleConnection(nc)
	}
}

func (ms *Microservice) handleConnection(nc net.Conn) {
	conn := protocol.NewConnection(nc)
	conn.ID = crypto.GenerateID(crypto.CONN)

	msg, err := protocol.Receive(conn.RW.Reader)
	if err != nil {
		log["console"].Error("Error while receiving message from connection: %v", err)
		return
	} else if msg.Type != protocol.HELLO {
		log["console"].Error("Wrong message type during handshake: %v", msg)
		return
	}

	err = protocol.Send(conn.RW.Writer, protocol.Message{
		ID:   msg.ID,
		Type: msg.Type,
		Code: protocol.SUCCESS,
	})
	if err != nil {
		log["console"].Error("handle Connection Send: %v", err)
		return
	}

	//!highly unsafe later change this to msg.Sender = ...
	go conn.ReceiveLoop(ms)
	if msg.Content == "AGENT" {
		ms.agentConn = conn
		go ms.SendHeartBeat(conn)
	} else {
		ms.LbConn = conn
	}
}

func (ms *Microservice) work(request protocol.Message) error {
	log["console"].Debug("Succesfully received message %v", request)

	if strings.ToLower(string(request.Type)) != String(ms.Service) {
		errStr := fmt.Sprintf("Wrong request message %v", request.Type)

		log["console"].Error("%v", errStr)

		return fmt.Errorf("%v", errStr)
	}

	ms.currentLoad.IncValue()
	defer ms.currentLoad.DecValue()

	ms.Service.HandleRequest(request)

	return nil
}

func (ms *Microservice) SendHeartBeat(conn *protocol.Connection) {
	msg := protocol.Message{
		Type:   protocol.HEARTBEAT,
		Sender: ms.String(),
	}

	for {
		time.Sleep(time.Duration(ms.heartBeatTimer) * time.Second)

		msg.ID = crypto.GenerateID(crypto.MESSAGE_ID)
		msg.Content = strconv.FormatUint(uint64(ms.currentLoad.GetValue()), 10)

		if err := protocol.Send(conn.RW.Writer, msg); err != nil {
			log["console"].Error("Error accured when trying to send heart beat to agent %v", err)
			break
		}
	}
}

// ##################### NODE METHODS ###########################
func (ms *Microservice) ReceiveHeartBeat(msg protocol.Message, conn *protocol.Connection) {

}

func (ms *Microservice) AsyncEvent(msg protocol.Message, conn *protocol.Connection) {
	var response protocol.Message

	switch msg.Type {
	case protocol.KILL:
		log["console"].Debug("Received kill from agent for %v", ms.Type)

		correctType := strings.ToUpper(ms.Type)

		//inform lb about exiting, don't care about response
		if _, err := ms.LbConn.SendRequest(protocol.Message{
			ID:      crypto.GenerateID(crypto.MESSAGE_ID),
			Type:    protocol.KILL,
			Sender:  ms.String(),
			Content: correctType,
		}); err != nil {
			response = protocol.Message{
				ID:     msg.ID,
				Type:   msg.Type,
				Code:   protocol.ERROR,
				Sender: ms.String(),
			}
		}

		//inform agent about exiting
		_ = protocol.Send(ms.agentConn.RW.Writer, protocol.Message{
			ID:     msg.ID,
			Type:   msg.Type,
			Code:   protocol.SUCCESS,
			Sender: ms.String(),
		})

		log["console"].Info("Exitting...")

		//small delay
		time.Sleep(100 * time.Millisecond)
		syscall.Exit(0)
	default:
		err := ms.work(msg)
		if err != nil {
			response = protocol.Message{
				ID:     msg.ID,
				Type:   msg.Type,
				Code:   protocol.ERROR,
				Sender: ms.String(),
			}

			if err := protocol.Send(conn.RW.Writer, response); err != nil {
				log["console"].Error("Error accured when trying to send durring AsyncEvent: %v", err)
				return
			}
		}
	}

}

func (ms *Microservice) HandShake(conn *protocol.Connection) {

}

func (ms *Microservice) String() string {
	return "MICROSERVICE"
}

// ##################### NODE METHODS ###########################
