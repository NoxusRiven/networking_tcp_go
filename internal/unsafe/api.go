package unsafe

//###############################################################
//#							CAUTION!!!!!!!!!!					#
//# 			AS FOLDER WHERE THIS FILE IS FROM				#
//#				THIS IS UNSAFE VERSION OF API WIHTOUT 			#
//#						CYPHER FOR TESTING ONLY					#
//#																#
//#																#
//# 	 DO NOT USE THIS IN ANY PRODUCTION OR INTERNET!!!!	 	#
//###############################################################

import (
	"bufio"
	"crypto/rsa"
	"fmt"
	"net"
	crypto "networking/tcp/internal/crypto"
	json "networking/tcp/internal/json"
	"networking/tcp/internal/logger"
	"networking/tcp/internal/protocol"
	"os"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

var log = logger.NewLoggers(
	logger.WithConsole(os.Stderr, os.Stderr),
	logger.WithBaseOptions(
		logger.PrefixField("api"),
		logger.FormatField(logger.BASE_PREFIX),
	),
)

/**
*TODO: make thread safe request for creating same lb
 */

const (
	CONNECTION_NUM = 4
)

// ##################################### STRUCTURES #####################################

type MessageExchange struct {
	request  protocol.Message
	response chan protocol.Message
}

type APIGateway struct {
	listener                 net.Listener
	controllerRequestChannel chan *MessageExchange

	controllerConn *protocol.Connection

	// type - list of loadbalancers
	lbInfo map[string]*protocol.LBalancerInfo
	// lb id - connection num of connections to lb (for performance reasons)
	lbConn map[string][]*protocol.Connection

	requestChannelMap map[string]chan *MessageExchange

	mu          sync.Mutex
	createGroup singleflight.Group

	privKey *rsa.PrivateKey
}

// ##################################### STRUCTURES #####################################

// ################################## CORE #####################################

func NewAPIGateway(port string) (*APIGateway, error) {
	ln, err := net.Listen("tcp", ":"+port)
	if err != nil {
		return nil, err
	}

	log["console"].Info("API Gateway listining on [::]: %v", port)

	return &APIGateway{
		listener: ln,
		lbInfo:   make(map[string]*protocol.LBalancerInfo),
		lbConn:   make(map[string][]*protocol.Connection),
	}, nil
}

func (api *APIGateway) Start(controllerAddr string) error {

	api.controllerRequestChannel = make(chan *MessageExchange)

	api.requestChannelMap = make(map[string]chan *MessageExchange)

	log["console"].Debug("Trying to connect to controller %v", controllerAddr)
	//for now force connection to controller (only endpoint to system), if later many controllers will be present connect to 'backup' one?
	conn, err := protocol.TryToConnect(controllerAddr, 30*time.Second)
	if err != nil {
		return err
	}

	api.controllerConn = conn

	defer api.controllerConn.Close()

	go api.controllerConn.ReceiveLoopChan(api)

	err = api.RegisterToController(api.controllerConn)
	if err != nil {
		return err
	}

	for {
		clientNC, err := api.listener.Accept()
		if err != nil {
			continue
		}

		cliConn := protocol.NewConnection(clientNC)

		cliConn.ID = crypto.GenerateID(crypto.CONN)

		fmt.Println("New Client accepted")
		go api.handleClient(cliConn)
	}
}

func (api *APIGateway) RegisterToController(conn *protocol.Connection) error {

	respChan, err := conn.SendRequestChan(protocol.Message{
		Type:    protocol.HELLO,
		Content: api.String(),
	})
	respHello := <-respChan

	if err != nil {
		return err
	}
	if respHello.Type != protocol.HELLO || respHello.Code != protocol.SUCCESS || respHello.Content != "CONTROLLER" {
		return logger.StrToError(log, "Controller responded with %v during handshake with api", respHello)
	}

	log["console"].Debug("Registered succesfully %v", respHello)

	// respSync := <-respChan

	// // first sync will happend after registration, every other will happen asynchronously
	// err = api.syncLoadBalancers(respSync)
	// if err != nil {
	// 	return err
	// }

	// log["console"].Debug("Sync response from controller %v", respSync)

	return nil
}

// checks if connection was present and updadtes data, if not creates new one
func (api *APIGateway) handleConnectionToLB(lb *protocol.LBalancerInfo) {

	//if connections exists, dont create new MsgExchnge and delete previous data
	conns, okConn := api.lbConn[lb.Base.ID]
	var conn *protocol.Connection
	if !okConn {
		log["console"].Debug("creating new MsgExchnge")
		api.requestChannelMap[lb.Base.ID] = make(chan *MessageExchange, CONNECTION_NUM)
	}

	// for every loadbalancer start CONNECTION_NUM of connections
	for i := 0; i < CONNECTION_NUM; i++ {

		//? Need 'raw' net.Dial, maybe can use TryConnect - look it up
		nc, err := net.DialTimeout("tcp", net.JoinHostPort(lb.Base.Host, lb.Base.Port), 3*time.Second)
		if err != nil {
			log["console"].Error("Error connecting to loadbalancer %s:%s, error: %v", lb.Base.Host, lb.Base.Port, err)
			continue
		}

		if !okConn {
			conn = protocol.NewConnection(nc)
			conn.ID = crypto.GenerateID(crypto.CONN)

		} else {
			//Just swap net.Conn, meta Connection data remains the same
			conn = conns[i]
			conn.Nc.Close()

			conn.Nc = nc
			RW := bufio.NewReadWriter(
				bufio.NewReader(nc),
				bufio.NewWriter(nc),
			)
			conn.RW = RW
		}

		go conn.ReceiveLoopChan(api)

		//? maybe if conn to lb isnt working return and mark it as unhealty, and dont check other connection (also send info to controller about it)

		//test if every connection works
		respChan, err := conn.SendRequestChan(protocol.Message{
			Type:    protocol.HELLO,
			Content: api.String(),
		})

		if err != nil {
			log["console"].Warning("Error while sending request %v", err)
			continue
		}
		resp, ok := <-respChan

		if !ok {
			log["console"].Warning("Channel closed")
			continue
		}

		if resp.Code != protocol.SUCCESS {
			log["console"].Warning("Loadbalancer %s:%s responsed with error code %d to heartbeat on %s connID, response: %v", lb.Base.Host, lb.Base.Port, resp.Code, conn.ID, resp)
			continue
		}

		//successfully connected to lb, now map them to thier data structures
		log["console"].Debug("Response from loadbalancer %s:%s on conn(ID-%s, LocAddr-%s): %v", lb.Base.Host, lb.Base.Port, conn.ID, conn.Nc.LocalAddr(), resp)

		api.mu.Lock()
		if !okConn {
			api.lbInfo[conn.ID] = lb
			api.lbConn[lb.Base.ID] = append(api.lbConn[lb.Base.ID], conn)
		}
		api.mu.Unlock()

		go api.messageWorker(conn)
	}
}

func (api *APIGateway) syncLoadBalancers(msg protocol.Message) error {

	lbList, err := json.FromJSON[[]*protocol.LBalancerInfo](msg.Content)
	if err != nil {
		return logger.StrToError(log, "Requested message: %v, error generated: %v", msg, err)
	}

	log["console"].Test("Converted json into lb list of size %v", len(lbList))

	existingByID := make(map[string]*protocol.LBalancerInfo)
	for _, l := range api.lbInfo {
		existingByID[l.Base.ID] = l
	}

	hasLB := len(existingByID) > 0
	skip := make([]bool, len(lbList))

	for i, lb := range lbList {
		log["console"].Test("SyncLoadbalancers - LB: %s:%s, ID: %s", lb.Base.Host, lb.Base.Port, lb.Base.ID)

		if hasLB {
			if _, exists := existingByID[lb.Base.ID]; exists {
				//find lb in api
				lbConns := api.lbConn[lb.Base.ID]
				if len(lbConns) <= 0 {
					log["console"].Error("SyncLoadBalancers - lbConns count is not higher then 0 for lb ID: %v", lb.Base.ID)
					continue
				}
				lbConnID := lbConns[0].ID
				existingLb := api.lbInfo[lbConnID]

				//change fields
				existingLb.Base.ID = lb.Base.ID
				existingLb.Base.NodeID = lb.Base.NodeID
				existingLb.Base.Host = lb.Base.Host
				existingLb.Base.Port = lb.Base.Port
				existingLb.Microservices = lb.Microservices
				existingLb.Base.Status = lb.Base.Status

				skip[i] = true
				log["console"].Test("Updated existing LB data %v", api.lbInfo[lbConnID])
				log["console"].Test("lb status: %v", api.lbInfo[lbConnID].Base.Status)
			}
		}
	}

	for i, lb := range lbList {
		if !skip[i] {
			log["console"].Test("Connecting to new LB: %s:%s, ID: %s", lb.Base.Host, lb.Base.Port, lb.Base.ID)
			api.handleConnectionToLB(lb)
		}
	}
	return nil
}

func (api *APIGateway) messageWorker(conn *protocol.Connection) {
	api.mu.Lock()
	lb := api.lbInfo[conn.ID]
	api.mu.Unlock()

	for msgEx := range api.requestChannelMap[lb.Base.ID] {
		// conn.Mu.Lock()
		// defer conn.Mu.Unlock()
		_, ok := api.lbInfo[conn.ID]
		if !ok {
			log["console"].Debug("None existant connection conn =  - stopping messageWroker\n")
			return
		}

		req := msgEx.request
		log["console"].Debug("Message worker got request: %v", req)

		go func(msgEx *MessageExchange) {

			err := conn.SendAndHandle(req, func(resp protocol.Message) error {
				log["console"].Debug("Message worker forwarding response: %v", resp)
				msgEx.response <- resp

				return nil
			})
			if err != nil {
				log["console"].Error("Error receiving message channel from loadbalancer on connID %s, error: %v", conn.ID, err)

				conn.Close()
				resp := protocol.Message{
					ID:      req.ID,
					Type:    req.Type,
					Code:    protocol.ERROR,
					Content: "Unable to connect to server",
				}
				msgEx.response <- resp

				return
			}
		}(msgEx)
	}

	//protocol.TryToConnect()
}

func (api *APIGateway) handleClient(cliConn *protocol.Connection) {
	defer cliConn.Close()

	for {
		cliRequest, err := protocol.Receive(cliConn.RW.Reader)
		if err != nil {
			log["console"].Error("Error while reading request from client: %v", err)
			return
		}

		log["console"].Debug("Received request from client: %v", cliRequest)

		if cliRequest.Type == "EXIT" {
			log["console"].Info("Client disconnected")
			return
		}

		reqPool := &MessageExchange{
			request:  cliRequest,
			response: make(chan protocol.Message, 8),
		}

		serviceTypeStr := cliRequest.Type
		v, err, _ := api.createGroup.Do(string(serviceTypeStr), func() (any, error) {
			lb := api.findLbForRequest(cliRequest)
			if lb == nil {
				return nil, fmt.Errorf("Unable to find loadbalancer for %v", serviceTypeStr)
			}

			return lb, nil
		})
		if err != nil {
			log["console"].Error("Find lb create group: %v", err)
			return
		}
		lb := v.(*protocol.LBalancerInfo)

		api.requestChannelMap[lb.Base.ID] <- reqPool

		for response := range reqPool.response {
			response.ID = cliRequest.ID

			//log["console"].Debug("trying to send response to client %v", response)
			cliConn.Mu.Lock()
			err = protocol.Send(cliConn.RW.Writer, response)
			cliConn.Mu.Unlock()

			if err != nil {
				log["console"].Error("Error while sending response to client: %v", err)
				return
			}

			log["console"].Debug("Sent response to client: %v", response)

			if !response.IsStream {
				close(reqPool.response)
			}
		}
	}

}

func (api *APIGateway) findLbForRequest(request protocol.Message) *protocol.LBalancerInfo {
	//TODO: later make better logic for choosing lb

	log["console"].Debug("Request type str: %v", string(request.Type))
	log["console"].Test("Api lb list size %v", len(api.lbInfo))
	var lb *protocol.LBalancerInfo
	for _, lbInf := range api.lbInfo {
		log["console"].Test("lb %v", lbInf)
		//check if current lb has requested ms, and if it is healthy
		if _, ok := lbInf.Microservices[protocol.ServiceType(request.Type)]; ok && lbInf.Base.Status == protocol.Healthy {
			//set first value and check if next has lower current load
			log["console"].Test("Hearly lb matching service %v", lbInf)
			if lb == nil || lbInf.Base.CurrentLoadCounter.GetValue() < lb.Base.CurrentLoadCounter.GetValue() {
				log["console"].Test("Set result lb %v", lbInf)
				lb = lbInf
			}
		}
	}

	log["console"].Test("Found lb :%v", lb)

	if lb == nil {
		respChan, err := api.controllerConn.SendRequestChan(protocol.Message{
			Type:    protocol.CREATE,
			Content: string(request.Type),
		})
		resp := <-respChan

		if resp.Content == "null" {
			log["console"].Error("Empty lb list: %v", resp)
		}

		log["console"].Debug("Response from controller after asking to create new lb for request: %v", resp)

		if err != nil {
			log["console"].Error("Error while sending request to controller to create %v ms for request: %v", request.Content, err)
			return nil
		}

		//api.update
		if resp.Type != protocol.UPDATE {
			log["console"].Error("Controller responded with type %v to  request for creating %v ms, response: %v", resp.Type, request.Content, resp)
			return nil
		}

		lbUpdate, err := json.FromJSON[*protocol.LBalancerInfo](resp.Content)
		if err != nil {
			log["console"].Error("Unable to covert from json to lb: %v", err)
			return nil
		}

		//if no lb conns are present connect to new found lb
		if len(api.lbConn[lbUpdate.Base.ID]) == 0 || len(api.lbInfo) == 0 {
			api.handleConnectionToLB(lbUpdate)
		}

		//get first connection to lb
		lbconn := api.lbConn[lbUpdate.Base.ID][0]
		lbfound := api.lbInfo[lbconn.ID]

		log["console"].Debug("lb microservices: %v", lbUpdate.Microservices)

		*lbfound = *lbUpdate
		lb = lbfound
	}

	return lb

}

// ##################################### CORE #####################################

// ################################# NODE METHODS #################################
func (api *APIGateway) HandShake(conn *protocol.Connection) {

	//go conn.ReceiveLoopChan(api)

	resp, err := conn.SendRequest(protocol.Message{
		Type:    protocol.HELLO,
		Content: api.String(),
	})
	if err != nil {
		log["console"].Error("Error while sending request: %v", err)
		conn.Close()

		return
	}

	switch resp.Content {
	case "LOADBALANCER":
		lb := api.lbInfo[conn.ID]

		if resp.Code != protocol.SUCCESS {
			log["console"].Error("Loadbalancer %s:%s responsed with error code %d to heartbeat on %s connID, response: %v", lb.Base.Host, lb.Base.Port, resp.Code, conn.ID, resp)
			return
		}

		go api.messageWorker(conn)
	case "CONTROLLER":
		if resp.Code != protocol.SUCCESS {
			log["console"].Error("Controller responsed with %v", resp)
			return
		}

		log["console"].Debug("Controller responded with: %v", resp)

	default:
		log["console"].Error("Unknow node responded with HELLO: %v", resp)

	}

}

func (api *APIGateway) ReceiveHeartBeat(msg protocol.Message, conn *protocol.Connection) {

}

func (api *APIGateway) AsyncEvent(msg protocol.Message, conn *protocol.Connection) {
	switch msg.Type {
	case protocol.UPDATE:
		code := protocol.SUCCESS
		if err := api.syncLoadBalancers(msg); err != nil {
			log["console"].Error("Async event - syncLoadBalancer(): %v", err)
			code = protocol.ERROR
		}

		if err := protocol.Send(conn.RW.Writer, protocol.Message{
			ID:   msg.ID,
			Type: msg.Type,
			Code: code,
		}); err != nil {
			log["console"].Error("Async event - Send(): %v", err)
			return
		}
	default:
		//log["console"].Debug("Forwarding to Client %v", msg)

		log["console"].Error("Unsuported async msg: %v", msg)
		return
	}
}

func (api *APIGateway) String() string {
	return "API"
}

// ################################# NODE METHODS #################################
