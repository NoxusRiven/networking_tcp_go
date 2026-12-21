package microservice

import "networking/tcp/internal/protocol"

//fields that all services should have
type ServiceFields struct {
	Parent *Microservice
}

//TODO: maybe rework interface to be handleRequest(msg) -> msg to leave networking for main microservice file
type Service interface {
	HandleRequest(request protocol.Message)
}
