package microservice

import (
	"networking/tcp/internal/protocol"
	"strconv"
	"time"
)

type PingService struct{ Fields ServiceFields }
type IdleService struct{ Fields ServiceFields }

func String(s Service) string {
	switch s.(type) {
	case *PingService:
		return "ping"
	case *IdleService:
		return "idle"
	default:
		return "none"
	}
}

//type LoginSerice struct{}

func (ping *PingService) HandleRequest(request protocol.Message) {
	curr_time := time.Now()

	response := protocol.Message{
		ID:      request.ID,
		Type:    request.Type,
		Code:    protocol.SUCCESS,
		Content: curr_time.Format("2006-01-02 15:04:05"),
	}

	log["console"].Debug("sending response to lb %v", response)

	lbConn := ping.Fields.Parent.LbConn
	lbConn.Mu.Lock()
	err := protocol.Send(lbConn.RW.Writer, response)
	lbConn.Mu.Unlock()

	if err != nil {
		log["console"].Error("sending response error %v", err)
		return
	}
}

func (idle *IdleService) HandleRequest(request protocol.Message) {
	//for now pre defined
	n := 10

	lbConn := idle.Fields.Parent.LbConn

	//sending work n times
	for i := 0; i < n; i++ {
		response := protocol.Message{
			ID:       request.ID,
			Type:     request.Type,
			IsStream: true,
			Code:     protocol.SUCCESS,
			Content:  strconv.Itoa(i),
		}

		lbConn.Mu.Lock()
		err := protocol.Send(lbConn.RW.Writer, response)
		lbConn.Mu.Unlock()
		if err != nil {
			log["console"].Error("sending response error %v", err)
			return
		}

		time.Sleep(time.Duration(2 * time.Second))
	}

	response := protocol.Message{
		ID:   request.ID,
		Type: request.Type,
		Code: protocol.SUCCESS,
	}

	log["console"].Debug("sending response to lb %v", response)
	lbConn.Mu.Lock()
	err := protocol.Send(lbConn.RW.Writer, response)
	lbConn.Mu.Unlock()
	if err != nil {
		log["console"].Error("sending response error %v", err)
		return
	}
}
