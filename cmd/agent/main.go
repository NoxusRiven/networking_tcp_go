package main

import (
	"flag"
	"fmt"
	"networking/tcp/internal/agent"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	var port int
	var baseMsPort uint64
	var nodeID string
	var heartbeat uint64
	flag.IntVar(&port, "port", 2222, "Port that will be used by agent")
	flag.Uint64Var(&baseMsPort, "msBasePort", 30000, "Port that will be used by agents microservices")
	flag.StringVar(&nodeID, "nodeID", "no-node-id-set", "Id of node cluster that agent is in")
	flag.Uint64Var(&heartbeat, "heartbeat", 5, "Heartbeat frequency in SECONDS")
	flag.Parse()

	agent, err := agent.NewAgent(fmt.Sprintf(":%d", port), uint16(baseMsPort), nodeID, uint8(heartbeat))
	if err != nil {
		fmt.Println("Error while creating agent", err)
	}

	agent.Start()

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)

	sig := <-sigChan
	fmt.Println("Received signal:", sig)

	fmt.Println("Agent shutdown complete")
	os.Exit(1)

	select {}
}
