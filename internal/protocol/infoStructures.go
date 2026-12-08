package protocol

import (
	"os"
	"sync"
)

type ServiceType string

const (
	PingService ServiceType = "PING"
	IdleService ServiceType = "IDLE"
)

var AllServiceTypes = []ServiceType{
	PingService,
	IdleService,
}

const (
	MAX_LB_PER_MSG_NODE = MAX_NODE_LOAD
)

type AgentInfo struct {
	Base NodeBase

	Microservices map[ServiceType][]*MsInfo

	MsCurrPort string

	Process *os.Process `json:"-"`

	Mu sync.RWMutex `json:"-"` // protects mutable fields
}

type MsInfo struct {
	Base NodeBase

	Type ServiceType

	PID     int
	Process *os.Process `json:"-"`

	Mu sync.RWMutex `json:"-"` // protects mutable fields
}

type LBalancerInfo struct {
	Base NodeBase

	Microservices map[ServiceType][]*MsInfo

	Process *os.Process `json:"-"`

	Mu sync.RWMutex `json:"-"` // protects mutable fields
}

func (lb *AgentInfo) Close() {
	lb.Mu.Lock()
	defer lb.Mu.Unlock()

	if lb.Process != nil {
		lb.Process.Kill()
		lb.Process = nil
	}
}

func (ms *MsInfo) Close() {

	if ms.Process != nil {
		ms.Process.Kill()
		ms.Process = nil
	}
}

// Copy funcs skipping mutexes

func (ms *MsInfo) Copy(src *MsInfo) {
	ms.Mu.Lock()
	defer ms.Mu.Unlock()

	ms.Base.Copy(&src.Base)
	ms.Type = src.Type
	ms.PID = src.PID
}

func (lb *AgentInfo) Copy(src *AgentInfo) {
	lb.Mu.Lock()
	defer lb.Mu.Unlock()

	lb.Base.Copy(&src.Base)
	lb.Microservices = src.Microservices
	lb.MsCurrPort = src.MsCurrPort
}

func (lb *LBalancerInfo) Copy(src *LBalancerInfo) {
	lb.Mu.Lock()
	defer lb.Mu.Unlock()

	lb.Base.Copy(&src.Base)
	lb.Microservices = src.Microservices
}
