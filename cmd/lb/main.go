package main

import (
	"flag"
	"fmt"
	"networking/tcp/internal/loadbalancer"
)

func main() {
	var port int
	var heartbeat uint64
	flag.IntVar(&port, "port", 1111, "Port that will be used by agent")
	flag.Uint64Var(&heartbeat, "heartbeat", 5, "Heartbeat frequency in SECONDS")
	flag.Parse()

	lb, err := loadbalancer.NewLoadBalancer(fmt.Sprintf(":%d", port), uint8(heartbeat))
	if err != nil {
		fmt.Println("Error while creating loadbalancer", err)
		return
	}

	lb.Start()

	select {}
}
