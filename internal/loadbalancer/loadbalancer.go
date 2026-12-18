package loadbalancer

import (
	"fmt"
	"net"
	crypto "networking/tcp/internal/crypto"
	json "networking/tcp/internal/json"
	"networking/tcp/internal/logger"
	"networking/tcp/internal/protocol"
	"networking/tcp/internal/utils"
	"os"
	"strings"
	"sync"
	"time"
)

var log logger.Loggers = logger.NewLoggers(
	logger.WithConsole(os.Stdout, os.Stderr),
	logger.WithBaseOptions(
		logger.PrefixField("lbalancer"),
		logger.FormatField(logger.BASE_PREFIX),
	),
)

type LoadBalancer struct {
	controllerConn *protocol.Connection

	msInfo map[protocol.ServiceType][]*protocol.MsInfo
	msConn map[string]*protocol.Connection

	msReserved map[string]uint32

	apiConn map[string]*protocol.Connection

	listener net.Listener

	mu sync.Mutex

	currentLoad utils.Counter

	hearBeatTimer uint8
}

func NewLoadBalancer(listPort string, heartbeat uint8) (*LoadBalancer, error) {
	listen, err := net.Listen("tcp", listPort)
	if err != nil {
		return nil, err
	}

	return &LoadBalancer{
		listener:      listen,
		msInfo:        make(map[protocol.ServiceType][]*protocol.MsInfo),
		msConn:        make(map[string]*protocol.Connection),
		msReserved:    make(map[string]uint32),
		apiConn:       make(map[string]*protocol.Connection),
		hearBeatTimer: heartbeat,
	}, nil
}

func (lb *LoadBalancer) Start() {
	log["console"].Info("listening on %s", lb.listener.Addr().String())

	for {
		nc, err := lb.listener.Accept()
		if err != nil {
			log["console"].Error("Accept error: %v", err)
			continue
		}

		log["console"].Info("Accepted connection from %s", nc.RemoteAddr().String())
		go lb.handleConnection(nc)
	}
}

func (lb *LoadBalancer) handleConnection(nc net.Conn) {

	conn, isController := lb.registerConnection(nc)
	//error accured or controller connected
	if conn == nil || isController {
		return
	}

	defer conn.Close()

	for {
		request, err := protocol.Receive(conn.RW.Reader)
		if err != nil {
			log["console"].Error("Handle connection: %v", err)
			return
		}

		go lb.handleRequest(request, conn)
	}
}

func (lb *LoadBalancer) registerConnection(nc net.Conn) (*protocol.Connection, bool) {
	conn := protocol.NewConnection(nc)

	request, err := protocol.Receive(conn.RW.Reader)
	if err != nil {
		log["console"].Error("Register connection: %v", err)
		return nil, false
	}

	if request.Type != protocol.HELLO {
		log["console"].Error("Expected handshake received: %v", request)
		return nil, false
	}

	isController := false
	if request.Content == "CONTROLLER" {
		log["console"].Debug("Got controller connection, conn: %v", (conn.Nc.LocalAddr().String() + " -> " + conn.Nc.RemoteAddr().String()))

		go conn.ReceiveLoop(lb)

		go lb.SendHeartBeat(conn)

		lb.controllerConn = conn

		isController = true
	}

	if err := protocol.Send(conn.RW.Writer, protocol.Message{
		ID:      request.ID,
		Type:    request.Type,
		Code:    protocol.SUCCESS,
		Content: lb.String(),
	}); err != nil {
		log["console"].Error("Send handshake: %v", err)
		conn.Close()
	}

	log["console"].Debug("Succesfull handshake: %v", request)

	return conn, isController
}

// should return nil only in case of timeout
func (lb *LoadBalancer) findService(msType protocol.ServiceType) *protocol.MsInfo {
	timeout := time.NewTimer(20 * time.Second)
	defer timeout.Stop()

	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()

	for {
		var best *protocol.MsInfo
		var minEffective uint32

		lb.mu.Lock()
		services := lb.msInfo[msType]

		for _, m := range services {
			if m.Base.Status != protocol.Healthy {
				continue
			}

			load := m.Base.CurrentLoadCounter.GetValue()
			reserved := uint32(lb.msReserved[m.Base.ID])

			effective := load + reserved
			log["console"].Debug("Found service %v with Status:%v, Load:%v, Reserved:%v", m.Base.ID, m.Base.Status, load, reserved)

			if effective >= uint32(protocol.MAX_MS_LOAD) || !m.Base.IsLoadStable(protocol.MAX_MS_LOAD) {
				continue
			}

			if best == nil || effective < minEffective {
				best = m
				minEffective = effective
			}
		}

		if best != nil {
			lb.msReserved[best.Base.ID]++
			lb.mu.Unlock()
			log["console"].Debug("Found ms: %v (effective: %v)", best.Base.ID, minEffective+1)
			return best
		}
		lb.mu.Unlock()

		select {
		case <-timeout.C:
			lb.mu.Lock()
			var details []string
			for _, m := range lb.msInfo[msType] {
				details = append(details, fmt.Sprintf(
					"{id:%s port:%s status:%v load:%d reserved:%d stable:%v}",
					m.Base.ID, m.Base.Port, m.Base.Status,
					m.Base.CurrentLoadCounter.GetValue(),
					lb.msReserved[m.Base.ID],
					m.Base.IsLoadStable(protocol.MAX_MS_LOAD),
				))
			}
			lb.mu.Unlock()
			log["console"].Error("Timeout on LB %s: no free %v service (count=%d): %v",
				lb.listener.Addr().String(), msType, len(details), details)
			return nil
		case <-ticker.C:
		}
	}
}

func (lb *LoadBalancer) handleRequest(request protocol.Message, conn *protocol.Connection) {

	var response protocol.Message
	var respChan <-chan protocol.Message = nil
	var err error

	switch request.Type {
	//microservice operations
	case protocol.PING:
		fallthrough
	case protocol.IDLE:
		lb.currentLoad.IncValue()
		defer lb.currentLoad.DecValue()

		//forward message to microservice
		msType := protocol.ServiceType(request.Type)

		// callControllerFunc := func(lb *LoadBalancer, request protocol.Message) protocol.Message {
		// 	msType = protocol.ServiceType(request.Type)

		// 	req := protocol.Message{
		// 		ID:      crypto.GenerateID(crypto.MESSAGE_ID),
		// 		Type:    protocol.UPDATE,
		// 		Content: lb.String(),
		// 	}

		// 	resp, err := lb.controllerConn.SendRequest(req)
		// 	if err != nil || !resp.IsCorrect(req.Type) {
		// 		return protocol.Message{
		// 			ID:      request.ID,
		// 			Type:    request.Type,
		// 			Code:    protocol.ERROR,
		// 			Content: err.Error(),
		// 		}
		// 	}

		// 	msMap, err := json.FromJSON[map[protocol.ServiceType][]*protocol.MsInfo](resp.Content)
		// 	if err != nil {
		// 		return protocol.Message{
		// 			ID:      request.ID,
		// 			Type:    request.Type,
		// 			Code:    protocol.ERROR,
		// 			Content: err.Error(),
		// 		}
		// 	}

		// 	existingByID := make(map[string]*protocol.MsInfo)
		// 	for _, mses := range lb.msInfo {
		// 		for _, ms := range mses {
		// 			existingByID[ms.Base.ID] = ms
		// 		}
		// 	}

		// 	var errList []string
		// 	for _, mses := range msMap {
		// 		for _, ms := range mses {
		// 			if _, ok := existingByID[ms.Base.ID]; ok {
		// 				continue
		// 			}

		// 			if err := lb.connectToMicroservice(ms); err != nil {
		// 				errList = append(errList, fmt.Sprintf("Cant connect %v", ms))
		// 			}

		// 		}
		// 	}

		// 	if len(errList) > 0 {
		// 		data, err := json.ToJSON(errList)
		// 		if err != nil {
		// 			data = err.Error()
		// 		}

		// 		return protocol.Message{
		// 			ID:      request.ID,
		// 			Type:    request.Type,
		// 			Code:    protocol.ERROR,
		// 			Content: data,
		// 		}
		// 	}

		// 	return protocol.Message{
		// 		Code: protocol.SUCCESS,
		// 	}
		// }

		// if len(services) < 1 {
		// 	msgStr := fmt.Sprintf("no services with type %s available", msType)
		// 	log["console"].Error("%v", msgStr)

		// 	resp := callControllerFunc(lb, request)
		// 	if resp.Code != protocol.SUCCESS {
		// 		break
		// 	}

		// 	//refresh lb data
		// 	services = lb.msInfo[msType]
		// }

		ms := lb.findService(msType)

		if ms == nil {
			response = protocol.Message{
				ID:      request.ID,
				Type:    request.Type,
				Code:    protocol.ERROR,
				Content: "No healthy service found",
			}
			break
		}

		lb.mu.Lock()
		msConn := lb.msConn[ms.Base.ID]
		lb.mu.Unlock()

		if msConn == nil {
			response = protocol.Message{
				ID:      request.ID,
				Type:    request.Type,
				Code:    protocol.ERROR,
				Content: "Connection to ms is nil",
			}
			break
		}

		log["console"].Debug("Sending ms request: %v", request)
		ms.Base.CurrentLoadCounter.IncValue()
		defer ms.Base.CurrentLoadCounter.DecValue()

		lb.mu.Lock()
		lb.msReserved[ms.Base.ID]--
		lb.mu.Unlock()

		respChan, err = msConn.SendRequestChan(request)

		//response, err = msConn.SendRequest(request)
		if err != nil {
			response = protocol.Message{
				ID:      request.ID,
				Type:    request.Type,
				Code:    protocol.ERROR,
				Content: err.Error(),
			}
		}
		log["console"].Debug("Request was sent successfuly: %v", request)

	default:
		response = protocol.Message{
			ID: request.ID, Type: request.Type, Code: protocol.ERROR, Content: "unknown command: " + string(request.Type),
		}
	}

	if respChan == nil {
		response.ID = request.ID

		lb.mu.Lock()
		err := protocol.Send(conn.RW.Writer, response)
		lb.mu.Unlock()

		if err != nil {
			log["console"].Error("Error sending response: %v", err)
			return
		}

	} else {

		for response := range respChan {
			response.ID = request.ID

			lb.mu.Lock()
			err := protocol.Send(conn.RW.Writer, response)
			lb.mu.Unlock()

			if err != nil {
				log["console"].Error("Error sending response: %v", err)
				return
			}
		}
	}
}

func (lb *LoadBalancer) SendHeartBeat(conn *protocol.Connection) {

	msg := protocol.Message{
		Type:   protocol.HEARTBEAT,
		Sender: lb.String(),
	}

	for {
		time.Sleep(time.Duration(lb.hearBeatTimer) * time.Second)

		msg.ID = crypto.GenerateID(crypto.MESSAGE_ID)
		msg.Content = fmt.Sprintf("%d", lb.currentLoad.GetValue())

		if err := protocol.Send(conn.RW.Writer, msg); err != nil {
			log["console"].Error("Error sending heartbeat: %v", err)
		}
	}
}

func parseMsFromMessage(msg protocol.Message) (*protocol.MsInfo, error) {
	if msg.Content == "" {
		err := logger.StrToError(log, "Empty message while parsing ms")
		return nil, err
	}

	log["console"].Debug("message:  %v\n", msg)

	dataSplit := strings.Split(msg.Content, ";")

	expectedSplitCount := 5
	if len(dataSplit) != expectedSplitCount {
		err := logger.StrToError(log, "Expected %d values while parsing ms, got: %v", expectedSplitCount, dataSplit)
		return nil, err
	}

	log["console"].Debug("Ms created from message (%v %v %v %v %v)", dataSplit[0], dataSplit[1], dataSplit[2], dataSplit[3], dataSplit[4])

	return &protocol.MsInfo{
		Base: protocol.NodeBase{
			ID:     dataSplit[0],
			Host:   dataSplit[1],
			Port:   dataSplit[2],
			NodeID: dataSplit[3],
		},
		Type: protocol.ServiceType(dataSplit[4]),
	}, nil
}

func (lb *LoadBalancer) connectToMicroservice(ms *protocol.MsInfo) error {
	address := net.JoinHostPort(ms.Base.Host, ms.Base.Port)

	conn, err := protocol.TryToConnect(address, 10*time.Second)
	if err != nil {
		return fmt.Errorf("timeout - connecting to microservice %s", address)
	}

	go conn.ReceiveLoopChan(lb)

	log["console"].Info("Connected to microservice: %s", address)

	handshakeResp, err := conn.SendRequest(protocol.Message{
		Type:    protocol.HELLO,
		Content: lb.String(),
	})
	//TODO: also check if ms sent you response
	if err != nil {
		return logger.StrToError(log, "Sending handshake to microservice %v", err)
	} else if handshakeResp.Code != protocol.SUCCESS || handshakeResp.Type != protocol.HELLO {
		return logger.StrToError(log, "Response from microservice %v", handshakeResp)
	}

	conn.Mu.Lock()
	lb.msInfo[ms.Type] = append(lb.msInfo[ms.Type], ms)
	lb.msConn[ms.Base.ID] = conn
	conn.Mu.Unlock()

	return nil
}

func (lb *LoadBalancer) handleRecover(request protocol.Message) protocol.Message {

	log["console"].Debug("request handle recover: %v", request)

	services, err := json.FromJSON[map[protocol.ServiceType][]*protocol.MsInfo](request.Content)
	if err != nil {
		return protocol.Message{
			ID:      request.ID,
			Type:    request.Type,
			Code:    protocol.ERROR,
			Content: err.Error(),
		}
	}

	for _, mses := range services {
		for _, ms := range mses {
			if ms.Base.Status == protocol.Unhealthy {
				log["console"].Error("Found ms but status is UNHEALTHY")
				continue
			}

			err := lb.connectToMicroservice(ms)
			if err != nil {
				log["console"].Error("connecting to ms %v: %v", ms, err)
				break
			}

			if ms.Process, err = os.FindProcess(ms.PID); err != nil {
				log["console"].Error("Finding ms process PID %v: %v", ms.PID, err)
				break
			}

			log["console"].Debug("Successfully recovered connection to ms %v", ms)
		}
	}

	return protocol.Message{
		ID:   request.ID,
		Type: request.Type,
		Code: protocol.SUCCESS,
	}
}

// ################################# NODE METHODS #################################
func (lb *LoadBalancer) HandShake(conn *protocol.Connection) {
	msg := protocol.Message{
		ID:      crypto.GenerateID(crypto.MESSAGE_ID),
		Type:    protocol.HELLO,
		Content: lb.String(),
	}

	resp, err := conn.SendRequest(msg)
	if err != nil {
		log["console"].Error("Send handshake: %v", err)
		conn.Close()
		return
	} else if !resp.IsCorrect(protocol.HELLO) {
		log["console"].Error("Received handshake: %v", err)
		return
	}

	log["console"].Debug("HandShake successfully completed - Received: %v", resp)

	//for now only ms conn will apply to this, but cant check it yet (if it is ms)
}

func (lb *LoadBalancer) ReceiveHeartBeat(msg protocol.Message, conn *protocol.Connection) {

}

func (lb *LoadBalancer) AsyncEvent(request protocol.Message, conn *protocol.Connection) {

	var response protocol.Message

	switch request.Type {
	case protocol.RECOVER:
		response = lb.handleRecover(request)
	//TODO: later extend this to parsing if update should add, delete or update ms data  (add - add, del - delete, nothing - just update) as a 6th part in msg
	case protocol.UPDATE:
		//update microservice data
		msList, err := json.FromJSON[[]*protocol.MsInfo](request.Content)
		if err != nil {
			response = protocol.Message{
				ID:      request.ID,
				Type:    protocol.UPDATE,
				Code:    protocol.ERROR,
				Content: err.Error(),
			}
			break
		}

		var updateErr error
		for _, ms := range msList {
			lb.mu.Lock()
			_, ok := lb.msConn[ms.Base.ID]
			lb.mu.Unlock()

			if !ok && ms.Base.Status != protocol.Unhealthy {
				if err := lb.connectToMicroservice(ms); err != nil {
					updateErr = err
					continue
				}
				log["console"].Debug("Successfully added ms to register %v:%v type:%v", ms.Base.Host, ms.Base.Port, ms.Type)
			} else {
				lb.mu.Lock()
				for _, found := range lb.msInfo[ms.Type] {
					if found.Base.ID == ms.Base.ID {
						found.Copy(ms, false)
						log["console"].Debug("updated ms: %v", found)
					}
				}
				lb.mu.Unlock()
			}
		}

		if updateErr != nil {
			response = protocol.Message{
				ID:      request.ID,
				Type:    protocol.UPDATE,
				Code:    protocol.ERROR,
				Content: updateErr.Error(),
			}
		} else {
			response = protocol.Message{ID: request.ID, Type: request.Type, Code: protocol.SUCCESS}
		}

	default:
		strErr := "unknown async command: " + string(request.Type) + "\n"
		log["console"].Error("%v", strErr)
		response = protocol.Message{
			ID:      request.ID,
			Type:    request.Type,
			Code:    protocol.ERROR,
			Content: strErr,
		}
	}

	lb.mu.Lock()
	err := protocol.Send(conn.RW.Writer, response)
	lb.mu.Unlock()
	if err != nil {
		log["console"].Error("AsyncEvent() - Error sending response: %v\n", err)
		return
	}

}

func (lb *LoadBalancer) String() string {
	return "LOADBALANCER"
}

// ################################# NODE METHODS #################################
