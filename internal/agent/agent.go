package agent

import (
	"fmt"
	"net"
	crypto "networking/tcp/internal/crypto"
	json "networking/tcp/internal/json"
	"networking/tcp/internal/logger"
	"networking/tcp/internal/platform"
	"networking/tcp/internal/protocol"
	"networking/tcp/internal/utils"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"time"
)

var log logger.Loggers = logger.NewLoggers(
	logger.WithConsole(os.Stdout, os.Stderr),
	logger.WithBaseOptions(
		logger.PrefixField("agent"),
		logger.FormatField(logger.BASE_PREFIX),
	),
)

const ()

type Agent struct {
	nodeID string

	controllerConnection *protocol.Connection

	//key is Conn ID
	msInfo map[string]*protocol.MsInfo
	//key is MsInfo ID
	msConn map[string]*protocol.Connection

	listener net.Listener

	mu sync.Mutex

	//adding to base port number for ms
	nextPortCount uint16

	currentLoad utils.Counter

	heartBeatTimer uint8
}

// TODO: handle getting free port and communicating it to controller
func NewAgent(lisPort string, basePort uint16, nodeID string, heartBeat uint8) (*Agent, error) {
	//listen, err := net.Listen("tcp", ":0")
	listen, err := net.Listen("tcp", lisPort)
	if err != nil {
		return nil, err
	}

	return &Agent{
		nodeID:         nodeID,
		listener:       listen,
		msInfo:         make(map[string]*protocol.MsInfo),
		msConn:         make(map[string]*protocol.Connection),
		nextPortCount:  basePort,
		heartBeatTimer: heartBeat,
	}, nil

}

// for now agent only listens for controller
func (a *Agent) Start() {
	log["console"].Debug("Agent listening for Controller on %s", a.listener.Addr().String())

	nc, err := a.listener.Accept()
	if err != nil {
		log["console"].Debug("Accept error %v", err)
		return
	}

	log["console"].Info("Accepted connection")

	a.handleConnection(nc)
}

func (a *Agent) handleConnection(nc net.Conn) {
	defer a.KillAllMS()
	conn := protocol.NewConnection(nc)
	defer conn.Close()

	msg, err := protocol.Receive(conn.RW.Reader)
	if err != nil {
		log["console"].Error("Receiving handshake message: %v", err)
		return
	} else if msg.Type != protocol.HELLO {
		log["console"].Error("Wrong message type during handshake: %v", msg)
		return
	}

	if msg.Content == "CONTROLLER" {
		log["console"].Debug("Found controller")
		a.handleController(conn)
	} else {
		log["console"].Error("Unknow node connected %v", msg)
		return
	}

	protocol.Send(conn.RW.Writer, protocol.Message{
		ID:      msg.ID,
		Type:    msg.Type,
		Code:    protocol.SUCCESS,
		Content: a.String(),
	})

	select {}
}

func (a *Agent) handleController(conn *protocol.Connection) {

	a.controllerConnection = conn

	go conn.ReceiveLoop(a)

	go a.SendHeartBeat(conn)
}

func (a *Agent) SendHeartBeat(conn *protocol.Connection) {

	msg := protocol.Message{
		Type:   protocol.HEARTBEAT,
		Sender: "AGENT",
	}

	for {
		time.Sleep(time.Duration(a.heartBeatTimer) * time.Second)
		msg.ID = crypto.GenerateID(crypto.MESSAGE_ID)

		// Overhead for packing services in a way where controller has least amount of work to parse serivces to update
		mapForController := make(map[protocol.ServiceType]map[string]*protocol.MsInfo)

		for _, service := range a.msInfo {
			if mapForController[service.Type] == nil {
				mapForController[service.Type] = make(map[string]*protocol.MsInfo)
			}
			mapForController[service.Type][service.Base.ID] = service
		}

		msData, err := json.ToJSON(mapForController)
		if err != nil {
			log["console"].Error("Parsing microservice data to json: %v", err)
			return
		}
		msg.Content = msData

		a.mu.Lock()
		if err := protocol.Send(conn.RW.Writer, msg); err != nil {
			log["console"].Error("Error sending heartbeat: %v", err)
		}
		a.mu.Unlock()
	}
}

func (a *Agent) GetNextPort() string {
	num := a.nextPortCount
	a.nextPortCount++

	return fmt.Sprintf("%d", num)
}

func (a *Agent) createMicroservice(host string, port string, ms_type string) (*protocol.MsInfo, error) {

	//Create exec Command
	cmd := exec.Command(
		platform.Executable("service"),
		"--port", port,
		"--type", ms_type,
		"--heartbeat", fmt.Sprintf("%d", a.heartBeatTimer),
	)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	err := cmd.Start()
	if err != nil {
		log["console"].Error("Error while starting ms process %v", err)
		return nil, logger.StrToError(log, "error start ms process: %v", err)
	}

	log["console"].Info("ms %s process started successfully! Pid: %d", ms_type, cmd.Process.Pid)

	ms := &protocol.MsInfo{
		Base: protocol.NodeBase{
			ID:            crypto.GenerateID(crypto.INSTANCE_NODE),
			NodeID:        a.nodeID,
			Host:          host,
			Port:          port,
			LastHeartbeat: time.Now(),
			Parent:        protocol.PARENT_MS,
		},
		PID:     cmd.Process.Pid,
		Process: cmd.Process,
		Type:    protocol.ServiceType(ms_type),
	}

	//check if connection works
	err = a.connectToMicroservice(ms)
	if err != nil {
		return nil, logger.StrToError(log, "Error while handling ms connection: %v", err)
	}

	return ms, nil
}

func (a *Agent) KillAllMS() {
	for _, ms := range a.msInfo {
		if ms == nil || ms.Process == nil {
			continue
		}
		ms.Process.Kill()

	}
}

func (a *Agent) connectToMicroservice(ms *protocol.MsInfo) error {

	msConn, err := protocol.TryToConnect(net.JoinHostPort(ms.Base.Host, ms.Base.Port), 5*time.Second)
	if err != nil {
		return logger.StrToError(log, "Error while trying to connect to microservice %v", ms)
	}

	//set heartbeat after connection to prevents infitite "Unhealty loop"
	ms.Base.LastHeartbeat = time.Now()

	go msConn.ReceiveLoop(a)

	resp, err := msConn.SendRequest(protocol.Message{
		ID:      crypto.GenerateID(crypto.MESSAGE_ID),
		Type:    protocol.HELLO,
		Content: a.String(),
	})

	//TODO: also check if node isnt a microservice
	if err != nil || !resp.IsCorrect(protocol.HELLO) {
		return logger.StrToError(log, "Error when recived response to handshake hello: %v", resp)
	}

	a.mu.Lock()
	ms.Base.LastHeartbeat = time.Now()
	a.msConn[ms.Base.ID] = msConn
	a.msInfo[msConn.ID] = ms
	a.mu.Unlock()

	go a.watchMsHealth(ms)

	log["console"].Debug("Successfully connected to ms: %v", ms)

	return nil
}

func (a *Agent) handleCreate(request protocol.Message) protocol.Message {
	serviceType := request.Content // e.g. "PING" — controller sends type in Content
	a.mu.Lock()
	port := a.GetNextPort()
	a.mu.Unlock()

	ms, err := a.createMicroservice("localhost", port, serviceType)
	if err != nil {
		return protocol.Message{
			ID:      request.ID,
			Type:    protocol.CREATE,
			Code:    protocol.ERROR,
			Content: err.Error(),
		}
	}

	msJson, err := json.ToJSON(ms)
	if err != nil {
		return protocol.Message{
			ID:      request.ID,
			Type:    protocol.CREATE,
			Code:    protocol.ERROR,
			Content: err.Error(),
		}
	}

	return protocol.Message{
		ID:      request.ID,
		Type:    protocol.CREATE,
		Code:    protocol.SUCCESS,
		Content: msJson,
	}
}

func (a *Agent) handleRecover(request protocol.Message) protocol.Message {
	//var services map[protocol.ServiceType][]*protocol.MsInfo

	log["console"].Debug("ms string: %v", request.Content)
	//err := json.DecodeContent(request.Content, &services)
	type Data struct {
		Services map[protocol.ServiceType][]*protocol.MsInfo `json:"services"`
		Port     string                                      `json:"port"`
	}

	agentRecover, err := json.FromJSON[Data](request.Content)
	if err != nil {
		return protocol.Message{
			ID:      request.ID,
			Type:    request.Type,
			Code:    protocol.ERROR,
			Content: err.Error(),
		}
	}

	uintConv, err := strconv.ParseUint(agentRecover.Port, 10, 16)
	if err != nil {
		log["console"].Error("Convert strint to uint16")
		return protocol.Message{
			ID:      request.ID,
			Type:    request.Type,
			Code:    protocol.ERROR,
			Content: err.Error(),
		}
	}

	//controller gives current gotta +1
	a.nextPortCount = uint16(uintConv) + 1

	services := agentRecover.Services
	//gather ms that failed to connect
	var errList []string

	for _, mses := range services {
		for _, ms := range mses {
			err := a.connectToMicroservice(ms)
			if err != nil {
				log["console"].Warning("connecting to ms %v: %v", ms, err)
				log["console"].Info("Restarting ms: %v-%v", ms.Base.ID, ms.Type)

				if err = a.restartMs(ms); err != nil {
					log["console"].Error("Restart ms %v: %v", ms.Base.ID, err)
					errList = append(errList, ms.Base.ID)
					continue
				}
			}

			if ms.Process, err = os.FindProcess(ms.PID); err != nil {
				log["console"].Error("Finding ms process PID %v: %v", ms.PID, err)
				errList = append(errList, ms.Base.ID)
				continue
			}

			log["console"].Debug("Successfully recovered connection to ms %v", ms)
		}
	}

	code := protocol.SUCCESS
	var data string
	if len(errList) > 0 {
		code = protocol.ERROR
		data, err = json.ToJSON(errList)
	}

	return protocol.Message{
		ID:      request.ID,
		Type:    request.Type,
		Code:    code,
		Content: data,
	}
}

func (a *Agent) handleKill(request protocol.Message) protocol.Message {

	serviceID := request.Content

	var foundMS *protocol.MsInfo
	a.mu.Lock()
	for _, ms := range a.msInfo {
		if ms.Base.ID == serviceID {
			foundMS = ms
			break
		}
	}
	if foundMS == nil {
		a.mu.Unlock()
		return protocol.Message{
			ID:      request.ID,
			Type:    request.Type,
			Code:    protocol.ERROR,
			Content: "service not found: " + serviceID,
		}
	}
	msConn := a.msConn[foundMS.Base.ID]
	a.mu.Unlock()

	response, err := msConn.SendRequest(protocol.Message{
		ID:   crypto.GenerateID(crypto.MESSAGE_ID),
		Type: protocol.KILL,
	})
	if err != nil {
		return protocol.Message{
			ID:      request.ID,
			Type:    request.Type,
			Code:    protocol.ERROR,
			Content: err.Error(),
		}
	} else if !response.IsCorrect(request.Type) {
		return protocol.Message{
			ID:      request.ID,
			Type:    request.Type,
			Code:    protocol.ERROR,
			Content: fmt.Sprintf("Invalid service response %v - handleKill()", response),
		}
	}

	var msCpy protocol.MsInfo
	msCpy.Copy(foundMS, false)

	a.mu.Lock()
	delete(a.msInfo, msConn.ID)
	delete(a.msConn, foundMS.Base.ID)
	msConn.Close()

	grouped := make(map[protocol.ServiceType][]*protocol.MsInfo)
	for _, ms := range a.msInfo {
		grouped[ms.Type] = append(grouped[ms.Type], ms)
	}
	a.mu.Unlock()

	data, err := json.ToJSON(grouped)
	if err != nil {
		return protocol.Message{
			ID:      request.ID,
			Type:    request.Type,
			Code:    protocol.ERROR,
			Content: fmt.Sprintf("Unable to parse msInfoService - AsyncEvent() %v", err),
		}
	}

	req := protocol.Message{
		ID:      crypto.GenerateID(crypto.MESSAGE_ID),
		Type:    protocol.UPDATE,
		Sender:  a.String(),
		Content: data,
	}

	resp, err := a.controllerConnection.SendRequest(req)
	if err != nil {
		return protocol.Message{
			ID:      request.ID,
			Type:    request.Type,
			Code:    protocol.ERROR,
			Content: fmt.Sprintf("Unable to receive message from controller - AsyncEvent() %v", err),
		}
	} else if !resp.IsCorrect(req.Type) {
		return protocol.Message{
			ID:      request.ID,
			Type:    request.Type,
			Code:    protocol.ERROR,
			Content: fmt.Sprintf("Wrong response from controller - AsyncEvent() %v", resp),
		}
	}

	log["console"].Info("Succesfully killed Microservice %v - %v:%v", msCpy.Base.ID, msCpy.Base.Host, msCpy.Base.Port)

	return protocol.Message{
		ID:      request.ID,
		Type:    request.Type,
		Code:    protocol.SUCCESS,
		Sender:  a.String(),
		Content: string(msCpy.Type),
	}
}

func (a *Agent) watchMsHealth(ms *protocol.MsInfo) {
	allowedDelay := 6 * time.Second

	for {
		a.mu.Lock()
		if _, exists := a.msConn[ms.Base.ID]; !exists {
			log["console"].Info("Stoped watch over %v - %v:%v", ms.Base.ID, ms.Base.Host, ms.Base.Port)
			a.mu.Unlock()
			return
		}
		a.mu.Unlock()

		timestamp := ms.Base.LastHeartbeat
		if time.Since(timestamp) > allowedDelay {
			a.mu.Lock()
			//Double check for safety
			if _, exists := a.msConn[ms.Base.ID]; !exists {
				log["console"].Info("Stoped watch over %v - %v:%v", ms.Base.ID, ms.Base.Host, ms.Base.Port)
				a.mu.Unlock()
				return
			}
			ms.Base.Status = protocol.Unhealthy
			a.mu.Unlock()

			log["console"].Debug("MS %v has status UNHEALTHY", ms.Base.ID)

			go a.restartMs(ms)
			return
		}

		time.Sleep(1 * time.Second)
	}
}

func (a *Agent) restartMs(ms *protocol.MsInfo) error {

	strErr := ""
	var prevConn *protocol.Connection
	var ok bool
	if ms.Process == nil {
		goto newMS
	}

	//Both of errors are more of an debug if process and connection were already finished
	if err := ms.Process.Kill(); err != nil {
		log["console"].Warning("killing microservice %v process: %v", ms.Base.ID, err)
	}

	prevConn, ok = a.msConn[ms.Base.ID]
	if ok {
		if err := prevConn.Nc.Close(); err != nil {
			log["console"].Warning("close previous microservice connection: %v", err)
		}
	}

newMS:
	log["console"].Test("restart ms: %v", ms)
	cmd := exec.Command(
		platform.Executable("service"),
		"--port", ms.Base.Port,
		"--type", string(ms.Type),
		"--heartbeat", fmt.Sprintf("%d", a.heartBeatTimer),
	)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	err := cmd.Start()
	if err != nil {
		strErr = fmt.Sprintf("Error while starting ms process %v", err)
		log["console"].Error("%v", strErr)
		return logger.StrToError(log, strErr)
	}

	ms.Process = cmd.Process
	ms.PID = ms.Process.Pid

	log["console"].Info("Restarted ms process %s-%s successfully! Pid: %d", ms.Base.ID, ms.Type, ms.Process.Pid)

	err = a.connectToMicroservice(ms)
	if err != nil {
		strErr = fmt.Sprintf("Connection to ms id-%v: %v", ms.Base.ID, err)
		log["console"].Error("%v", strErr)
		return logger.StrToError(log, strErr)
	}

	return nil
}

func (a *Agent) updateAndHandleMSLoadCounter(ms *protocol.MsInfo, msgContent string) {
	val, err := strconv.ParseUint(msgContent, 10, 64)
	if err != nil {
		log["console"].Error("Unable to parse string to int %v", msgContent)
		return
	}

	ms.Base.CurrentLoadCounter.UpdateValue(uint32(val))
	log["console"].Debug("Current ms load: %v", ms.Base.CurrentLoadCounter.GetValue())

	//? not sure if this will work correctly (90% should)
	if !ms.Base.IsLoadStable(protocol.MAX_MS_LOAD) {
		ms.Base.Status = protocol.Busy
	} else if ms.Base.CurrentLoadCounter.GetValue() == 0 {
		ms.Base.Status = protocol.Inactive
	} else if ms.Base.IsLoadStable(protocol.MAX_MS_LOAD) && ms.Base.Status != protocol.Healthy {
		ms.Base.MarkAsHealthy(true)
	}
}

func (a *Agent) updateMsHeartbeat(ms *protocol.MsInfo) {
	ms.Mu.Lock()
	defer ms.Mu.Unlock()

	ms.Base.LastHeartbeat = time.Now()
	ms.Base.MarkAsHealthy(false)
	log["console"].Debug("Microservice %v heartbeat is %v", ms.Base.ID, ms.Base.LastHeartbeat)
}

// ################################# NODE METHODS #################################
func (a *Agent) HandShake(conn *protocol.Connection) {

}

func (a *Agent) ReceiveHeartBeat(msg protocol.Message, conn *protocol.Connection) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if ms, ok := a.msInfo[conn.ID]; ok {
		a.updateAndHandleMSLoadCounter(ms, msg.Content)
		a.updateMsHeartbeat(ms)
	} else {
		log["console"].Error("Unknown microservice in connection with id - ReceiveHeartBeat: %v", conn.ID)
	}
}

func (a *Agent) AsyncEvent(request protocol.Message, conn *protocol.Connection) {

	var response protocol.Message

	switch request.Type {
	case protocol.CREATE:
		response = a.handleCreate(request)
	case protocol.RECOVER:
		response = a.handleRecover(request)
	case protocol.KILL:
		response = a.handleKill(request)

	default:
		response = protocol.Message{
			ID: request.ID, Type: request.Type, Code: protocol.ERROR, Content: "unknown async command: " + string(request.Type),
		}
	}

	a.mu.Lock()
	if err := protocol.Send(conn.RW.Writer, response); err != nil {
		log["console"].Error("Async Event - Error sending response: %v", err)
		return
	}
	a.mu.Unlock()
}

func (a *Agent) String() string {
	return "AGENT"
}

// ################################# NODE METHODS #################################
