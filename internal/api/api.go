package api

import (
	"bufio"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"math"
	"net"
	crypto "networking/tcp/internal/crypto"
	json "networking/tcp/internal/json"
	"networking/tcp/internal/logger"
	"networking/tcp/internal/protocol"
	"os"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
	"golang.org/x/time/rate"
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

	//per second
	RATE_LIMIT = 6
)

const (
	DEBUG_FILE = "safe.state.json"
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

	CurrentClientLoad map[protocol.ServiceType]uint32 `json:"clientLoad"`

	//to resolve conflicts when clients are pending for new lbs
	LbReserved map[string]uint32 `json:"reservedLbs"`

	// type - list of loadbalancers
	LbInfo map[string]*protocol.LBalancerInfo `json:"lbs"`
	// lb id - connection num of connections to lb (for performance reasons)
	lbConn map[string][]*protocol.Connection

	requestChannelMap map[string]chan *MessageExchange

	mu sync.RWMutex
	// not used yet but reminder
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
		listener:          ln,
		LbInfo:            make(map[string]*protocol.LBalancerInfo),
		lbConn:            make(map[string][]*protocol.Connection),
		LbReserved:        make(map[string]uint32),
		CurrentClientLoad: make(map[protocol.ServiceType]uint32),
	}, nil
}

func (api *APIGateway) genereateKeyFiles() {
	privKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}

	privateBytes, err := x509.MarshalPKCS8PrivateKey(privKey)
	if err != nil {
		panic(err)
	}

	privatePEM := pem.EncodeToMemory(&pem.Block{
		Type:  "PRIVATE KEY",
		Bytes: privateBytes,
	})

	err = os.WriteFile("private.pem", privatePEM, 0600)
	if err != nil {
		panic(err)
	}

	publicBytes, err := x509.MarshalPKIXPublicKey(&privKey.PublicKey)
	if err != nil {
		panic(err)
	}

	publicPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "PUBLIC KEY",
		Bytes: publicBytes,
	})

	err = os.WriteFile("public.pem", publicPEM, 0644)
	if err != nil {
		panic(err)
	}

	fmt.Println("RSA keys successfully generated!")

	if !api.findKeyFiles() {
		panic("Keys not found after generating them!")
	}
}

func (api *APIGateway) findKeyFiles() bool {
	privateData, err := os.ReadFile("private.pem")
	if err != nil {
		log["console"].Warning("Couldn't read private key file: %v", err)
		return false
	}

	privateBlock, _ := pem.Decode(privateData)
	if privateBlock == nil {
		log["console"].Error("Couldn't decode private key data: %v", err)
		return false
	}

	privateParsed, err := x509.ParsePKCS8PrivateKey(privateBlock.Bytes)
	if err != nil {
		log["console"].Error("Couldn't parse private key data: %v", err)
		return false
	}

	privKey, ok := privateParsed.(*rsa.PrivateKey)
	if !ok {
		log["console"].Error("Couldn't convert private key data to private key structure - Private key is not RSA")
		return false
	}

	api.privKey = privKey

	//public key will be derived from private, but public key file must exist
	_, err = os.ReadFile("public.pem")
	if err != nil {
		log["console"].Error("Couldn't read public key file: %v", err)
		return false
	}

	fmt.Println("Keys successfully loaded!")

	return true
}

func (api *APIGateway) Start(controllerAddr string) error {

	go api.saveStateToFile()

	foundKeys := api.findKeyFiles()
	if !foundKeys {
		api.genereateKeyFiles()
	}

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

	go api.raportCurrentCliLoad()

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

func (api *APIGateway) raportCurrentCliLoad() {
	sentZero := true

	for {
		time.Sleep(200 * time.Millisecond)

		api.mu.RLock()
		hasLoad := false
		snapshot := make(map[protocol.ServiceType]uint32, len(api.CurrentClientLoad))
		for sType, count := range api.CurrentClientLoad {
			snapshot[sType] = count
			if count > 0 {
				hasLoad = true
			}
		}
		api.mu.RUnlock()

		if !hasLoad && sentZero {
			continue
		}

		data, err := json.ToJSON(snapshot)
		if err != nil {
			log["console"].Error("Unable to parse json - raportCurrentCliLoad(): %v", err)
			continue
		}

		response, err := api.controllerConn.SendRequest(protocol.Message{
			Type:    protocol.UPDATE,
			Sender:  api.String(),
			Content: data,
		})
		if err != nil {
			log["console"].Error("SendRequest - raportCurrentCliLoad(): %v", err)
			continue
		}

		if !response.IsCorrect(protocol.UPDATE) {
			log["console"].Error("Incorrect request response - raportCurrentCliLoad(): %v", response)
			continue
		}

		sentZero = !hasLoad
	}
}

func (api *APIGateway) saveStateToFile() {
	for {
		time.Sleep(1 * time.Second)

		saveFile := DEBUG_FILE
		file, err := os.OpenFile(saveFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0664)
		if err != nil {
			log["console"].Error("Opening file: %v", err)
			return
		}
		defer file.Close()

		apiJson, err := json.ToJSON(api)
		if err != nil {
			log["console"].Error("Converting to JSON: %v", err)
			return
		}

		size, err := file.Write([]byte(apiJson))
		if err != nil {
			log["console"].Error("Writing to file: %v", err)
			return
		}

		//force to flush contents to file
		if err := file.Sync(); err != nil {
			log["console"].Error("Sync file: %v", err)
			return
		}
		file.Close()

		log["console"].Debug("Succesfully written %v to file %v", size, saveFile)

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
			api.LbInfo[conn.ID] = lb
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

	log["console"].Debug("Converted json into lb list of size %v", len(lbList))

	existingByID := make(map[string]*protocol.LBalancerInfo)
	for _, l := range api.LbInfo {
		existingByID[l.Base.ID] = l
	}

	hasLB := len(existingByID) > 0
	skip := make([]bool, len(lbList))

	for i, lb := range lbList {
		log["console"].Debug("SyncLoadbalancers - LB: %s:%s, ID: %s", lb.Base.Host, lb.Base.Port, lb.Base.ID)

		if hasLB {
			if _, exists := existingByID[lb.Base.ID]; exists {
				//find lb in api
				lbConns := api.lbConn[lb.Base.ID]
				if len(lbConns) <= 0 {
					log["console"].Error("SyncLoadBalancers - lbConns count is not higher then 0 for lb ID: %v", lb.Base.ID)
					continue
				}
				lbConnID := lbConns[0].ID
				existingLb := api.LbInfo[lbConnID]

				// change fields (using Copy method so counter isn't overwritten)
				existingLb.Copy(lb, false)

				skip[i] = true
				log["console"].Debug("Updated existing LB data %v", api.LbInfo[lbConnID])
				log["console"].Debug("lb status: %v", api.LbInfo[lbConnID].Base.Status)
			}
		}
	}

	for i, lb := range lbList {
		if !skip[i] {
			log["console"].Debug("Connecting to new LB: %s:%s, ID: %s", lb.Base.Host, lb.Base.Port, lb.Base.ID)
			api.handleConnectionToLB(lb)
		}
	}
	return nil
}

func (api *APIGateway) messageWorker(conn *protocol.Connection) {
	api.mu.Lock()
	lb, ok := api.LbInfo[conn.ID]

	if !ok || lb == nil {
		log["console"].Error("No lb found with connection ID: %v", conn.ID)
		return
	}

	lbID := lb.Base.ID
	msgExChan, ok := api.requestChannelMap[lbID]
	api.mu.Unlock()

	if !ok || msgExChan == nil {
		log["console"].Error("No message exchange channel found with lb: %v", lb)
		return
	}

	for msgEx := range msgExChan {

		api.mu.Lock()
		_, ok := api.LbInfo[conn.ID]
		api.mu.Unlock()
		if !ok {
			log["console"].Debug("None existant connection conn - stopping messageWroker\n")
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
}

func (api *APIGateway) handleCliHandshake(conn *protocol.Connection) (protocol.Message, []byte) {
	var resp protocol.Message

	var clientPubKey *rsa.PublicKey
	var aesKey []byte
	var encKey string

	msg, err := protocol.Receive(conn.RW.Reader)
	if err != nil {
		log["console"].Error("Error while reading handshake from client: %v", err)
		resp = protocol.Message{
			ID:   msg.ID,
			Type: protocol.HELLO,
			Code: protocol.ERROR,
		}
		goto send
	}

	clientPubKey, err = crypto.ParsePublicKeyBase64(msg.Keys.CliPubKey)
	if err != nil {
		log["console"].Error("api: invalid client public key: %v", err)
		resp = protocol.Message{
			ID:   msg.ID,
			Type: protocol.HELLO,
			Code: protocol.ERROR,
		}
		goto send
	}

	aesKey, err = crypto.GenerateAESKey()
	if err != nil {
		log["console"].Error("api: couldn't generate aes key: %v", err)
		resp = protocol.Message{
			ID:   msg.ID,
			Type: protocol.HELLO,
			Code: protocol.ERROR,
		}
		goto send
	}

	encKey, err = crypto.EncryptSessionKey(clientPubKey, aesKey)
	if err != nil {
		log["console"].Error("api: encrypt handshake ack: %v", err)
		resp = protocol.Message{
			ID:   msg.ID,
			Type: protocol.HELLO,
			Code: protocol.ERROR,
		}
		goto send
	}

	resp = protocol.Message{
		ID:   msg.ID,
		Type: protocol.HELLO,
		Code: protocol.SUCCESS,
		Keys: crypto.KeyPayload{
			AesKey: encKey,
		},
	}

send:
	if err := protocol.Send(conn.RW.Writer, resp); err != nil {
		log["console"].Error("api: failed to send handshake response: %v", err)
	}

	return resp, aesKey
}

func (api *APIGateway) handleClient(cliConn *protocol.Connection) {
	defer cliConn.Close()

	resp, cliAes := api.handleCliHandshake(cliConn)
	if resp.Code != protocol.SUCCESS {
		return
	}

	// limits client requests to RATE_LIMIT - 1 per second
	limiter := rate.NewLimiter(rate.Limit(RATE_LIMIT), 1)

	for {
		cliRequest, err := protocol.Receive(cliConn.RW.Reader)
		if err != nil {
			log["console"].Error("Error while reading request from client: %v", err)
			return
		}

		// if rate is exceeded drop request and responde to cli with explanation
		if !limiter.Allow() {
			cliConn.Mu.Lock()
			_ = protocol.Send(cliConn.RW.Writer, protocol.Message{
				ID:      cliRequest.ID,
				Type:    cliRequest.Type,
				Code:    protocol.ERROR,
				Content: "rate limit exceeded",
			})
			cliConn.Mu.Unlock()
			continue
		}

		log["console"].Debug("Received request from client: %v", cliRequest)

		if cliRequest.Type == "EXIT" {
			log["console"].Info("Client disconnected")
			return
		}

		reqDecrypted, err := crypto.DecryptAES(cliRequest.Content, cliAes)
		if err != nil {
			log["console"].Error("Error while trying to decrypt request request from client: %v", err)
			return
		}

		log["console"].Debug("Decrypted cli message %v", cliRequest.Content)

		request := cliRequest
		request.Content = reqDecrypted
		request.Keys = crypto.KeyPayload{}

		reqPool := &MessageExchange{
			request:  request,
			response: make(chan protocol.Message, 8),
		}

		serviceType := protocol.ServiceType(cliRequest.Type)

		api.mu.Lock()
		api.CurrentClientLoad[serviceType]++
		api.mu.Unlock()

		lb := api.findLbForRequest(serviceType)
		if lb == nil {
			return
		}

		lb.Base.CurrentLoadCounter.IncValue()

		//after incrementing load counter, reserved gets decremented
		api.mu.Lock()
		api.LbReserved[lb.Base.ID]--
		api.mu.Unlock()

		api.requestChannelMap[lb.Base.ID] <- reqPool

		var responseCli protocol.Message
		for response := range reqPool.response {
			response.ID = request.ID

			//log["console"].Debug("trying to send response to client %v", response)
			encDataBytes, err := crypto.EncryptAES(response.Content, cliAes)
			if err != nil {
				log["console"].Error("Error encrypting response: %v", err)
				return
			}

			encData := base64.StdEncoding.EncodeToString(encDataBytes)

			responseCli = response
			responseCli.Content = encData

			cliConn.Mu.Lock()
			err = protocol.Send(cliConn.RW.Writer, responseCli)
			cliConn.Mu.Unlock()

			if err != nil {
				log["console"].Error("Error while sending response to client: %v", err)
				return
			}

			log["console"].Debug("Sent response to client: %v", responseCli)

			if !response.IsStream {
				close(reqPool.response)
			}
		}
		lb.Base.CurrentLoadCounter.DecValue()

		api.mu.Lock()
		api.CurrentClientLoad[serviceType]--
		api.mu.Unlock()
	}

}

func (api *APIGateway) findLbForRequest(serviceType protocol.ServiceType) *protocol.LBalancerInfo {
	var lb *protocol.LBalancerInfo
	var prevServices []*protocol.MsInfo
	var bestLoadPerService float32 = math.MaxFloat32

	timer := time.NewTimer(10 * time.Second)
	for {

		api.mu.Lock()
		for _, lbInf := range api.LbInfo {
			services, ok := lbInf.Microservices[serviceType]
			if !ok || len(services) == 0 || !lbInf.Base.IsHealthy() {
				continue
			}

			currLoadPerService := float32(lbInf.Base.CurrentLoadCounter.GetValue()) / float32(len(services))

			if lb == nil ||
				currLoadPerService < bestLoadPerService ||
				(currLoadPerService == bestLoadPerService && len(services) > len(prevServices)) {

				lb = lbInf
				prevServices = services
				bestLoadPerService = currLoadPerService
			}
		}
		api.mu.Unlock()

		if lb == nil {
			continue
		}

		if lb.Base.IsLoadStable(protocol.MAX_LB_LOAD) {
			api.mu.Lock()
			reservedCount, isReserved := api.LbReserved[lb.Base.ID]
			api.mu.Unlock()

			if isReserved && reservedCount >= protocol.MAX_LB_LOAD {
				continue
			}

			api.mu.Lock()
			//safe increment of new lb
			api.LbReserved[lb.Base.ID]++
			api.mu.Unlock()
			break
		}

		//if load isnt stable wait for stable loadbalancer to arrive
		select {
		case <-timer.C:
			log["console"].Error("Timeout: no healthy loadbalancer found")

		case <-time.After(200 * time.Millisecond):
			continue

		}

		break
	}

	log["console"].Debug("Found lb :%v", lb)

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
		lb := api.LbInfo[conn.ID]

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
