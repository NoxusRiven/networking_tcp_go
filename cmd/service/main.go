package main

import (
	"flag"
	"fmt"
	"networking/tcp/internal/microservice"
	"strings"
)

func determineService(ms *microservice.Microservice, service_type string) {
	f := microservice.ServiceFields{Parent: ms}

	switch service_type {
	case "ping":
		ms.Service = &microservice.PingService{Fields: f}
	case "idle":
		ms.Service = &microservice.IdleService{Fields: f}
	}
}

func main() {
	var port int
	var service_type string
	var heartbeat uint64

	flag.IntVar(&port, "port", 10001, "Port that will be used by service")
	flag.StringVar(&service_type, "type", "error", "Type of service intended to run")
	flag.Uint64Var(&heartbeat, "heartbeat", 5, "Heartbeat frequency in SECONDS")
	flag.Parse()

	ms, err := microservice.NewMicroservice(fmt.Sprintf(":%d", port), uint8(heartbeat))
	if err != nil {
		fmt.Println("Error while creating ms", err)
		return
	}

	service_type = strings.ToLower(service_type)

	determineService(ms, service_type)

	ms.Start(service_type)
}
