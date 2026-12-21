package protocol

import (
	"bufio"
	"fmt"
	"net"
	"networking/tcp/internal/crypto"
	"sync"
	"sync/atomic"
	"time"
)

type ConnectionType int

const (
	ConnUnknown ConnectionType = iota
	ConnAPI
	ConnAgent
	ConnLB
)

const (
	CONN_TIMEOUT = 30
)

type Connection struct {
	ID string

	Reconnecting atomic.Bool

	Nc net.Conn
	RW *bufio.ReadWriter

	pending map[string]chan Message

	Mu   sync.Mutex
	RWmu sync.RWMutex

	closeOnce sync.Once
}

// All connection should try to reconnect unless u have a reason/other handlers regarding this topic
func NewConnection(nc net.Conn) *Connection {
	conn := Connection{
		Nc:      nc,
		pending: make(map[string]chan Message),
		RW: bufio.NewReadWriter(
			bufio.NewReader(nc),
			bufio.NewWriter(nc),
		),
	}

	conn.Reconnecting.Store(true)

	return &conn
}

func (c *Connection) Close() {
	c.closeOnce.Do(func() {
		c.Reconnecting.Store(false)
		c.Nc.Close()
	})
}

// this has to be set before sendRequest, always
func (c *Connection) ReceiveLoop(node Node) {
	for {
		msg, err := Receive(c.RW.Reader)
		if err != nil {
			fmt.Println("[Receive Loop][ERROR]", c.ID, ": ", err)
			if !c.tryToReconnect() {
				return
			}
			//renew handshake for this connection
			go node.HandShake(c)
			continue
		}

		if ch, ok := c.pending[msg.ID]; ok {
			ch <- msg
			delete(c.pending, msg.ID)
			continue
		}

		switch msg.Type {
		case HEARTBEAT:
			go node.ReceiveHeartBeat(msg, c)
		default:
			go node.AsyncEvent(msg, c)
		}

		//this can be 100% simplified with some if statments and no switch
		//TODO: use it after refactoring node

		// var nodeB any = NodeBase{}
		// worker, okW := nodeB.(WorkerNode)
		// manager, okM := nodeB.(ManagerNode)

		// if !okW && !okM {
		// 	continue
		// }
		// switch msg.Type {
		// case HEARTBEAT:
		// 	if okM {
		// 		go manager.ReceiveHeartBeat(msg, c)
		// 	}
		// default:
		// 	if okW {
		// 		go worker.AsyncEvent(msg, c)
		// 	}
		// }
	}
}

// To trigger AsyncEvent SendRequest variant has to be used
func (c *Connection) SendRequest(msg Message) (Message, error) {
	if msg.ID == "" {
		msg.ID = crypto.GenerateID(4)
	}

	ch := make(chan Message, 1)

	c.Mu.Lock()
	c.pending[msg.ID] = ch
	fmt.Println("[Send Request]: started pending on key", msg.ID, "and conn(ID-", c.ID, ", ", c.Nc.LocalAddr(), "->", c.Nc.RemoteAddr(), ")")
	c.Mu.Unlock()

	fmt.Println("[Send Request]: full message: ", msg)
	c.Mu.Lock()
	err := Send(c.RW.Writer, msg)
	c.Mu.Unlock()

	if err != nil {
		c.Mu.Lock()
		delete(c.pending, msg.ID)
		close(ch)
		c.Mu.Unlock()
		return Message{}, err
	}

	select {
	case resp := <-ch:
		return resp, nil
	case <-time.After(CONN_TIMEOUT * time.Second):
		c.Mu.Lock()
		delete(c.pending, msg.ID)
		c.Mu.Unlock()

		return Message{}, fmt.Errorf("timeout - %v", msg)
	}
}

func (c *Connection) SendRequestChan(msg Message) (<-chan Message, error) {
	if msg.ID == "" {
		msg.ID = crypto.GenerateID(crypto.MESSAGE_ID)
	}

	ch := make(chan Message, 1)

	c.Mu.Lock()
	c.pending[msg.ID] = ch
	fmt.Println("[Send Request Chan]: started pending on key", msg.ID, "and conn(ID-", c.ID, ", ", c.Nc.LocalAddr(), "->", c.Nc.RemoteAddr(), ")")
	c.Mu.Unlock()

	fmt.Println("[Send Request Chan]: full message: ", msg)
	c.Mu.Lock()
	err := Send(c.RW.Writer, msg)
	c.Mu.Unlock()

	if err != nil {
		c.Mu.Lock()
		delete(c.pending, msg.ID)
		close(ch)
		c.Mu.Unlock()
		return nil, err
	}
	return ch, nil
}

func (c *Connection) ReceiveLoopChan(node Node) {
	for {
		msg, err := Receive(c.RW.Reader)
		if err != nil {
			fmt.Println("[Receive Loop Chan][ERROR]:", c.ID, ": ", err)
			if !c.tryToReconnect() {
				c.Close()
				return
			}

			//renew handshake for this connection
			go node.HandShake(c)
			continue
		}

		fmt.Println("Received message:", msg, "by node:", node.String())
		c.Mu.Lock()
		ch, ok := c.pending[msg.ID]
		c.Mu.Unlock()
		if ok {

			ch <- msg
			if !msg.IsStream {
				c.Mu.Lock()
				delete(c.pending, msg.ID)
				close(ch)
				c.Mu.Unlock()
			}
			continue
		}

		switch msg.Type {
		case HEARTBEAT:
			go node.ReceiveHeartBeat(msg, c)
		default:
			go node.AsyncEvent(msg, c)
		}
	}
}

// TODO: for now this only works for chan but refactor and combine chan and normal send/receive in one, and make it private, this should be public api
func (c *Connection) SendAndHandle(msg Message, handler func(Message) error) error {
	respChan, err := c.SendRequestChan(msg)
	if err != nil {
		return fmt.Errorf("[ERROR]: Problem accured when SendRequestChan returned channel: %v\n", err)
	}

	n := time.Duration(CONN_TIMEOUT * time.Second)

	for respChan != nil {
		select {
		case resp, ok := <-respChan:
			if !ok {
				respChan = nil
				continue
			}

			err := handler(resp)
			if err != nil {
				return fmt.Errorf("[ERROR]: Handler failed: %v\n", err)
			}
		case <-time.After(n):
			return fmt.Errorf("[ERROR]: timeout after %vsec", n.Seconds())
		}
	}

	return nil
}

func (c *Connection) tryToReconnect() bool {

	if !c.Reconnecting.Load() {
		return false
	}

	addr := c.Nc.RemoteAddr().String()

	conn, err := TryToConnect(addr, CONN_TIMEOUT*time.Second)
	if err != nil {
		fmt.Println(err)
		return false
	}
	_ = c.Nc.Close()

	c.Nc = conn.Nc
	c.RW = conn.RW

	fmt.Println("[tryToReconnect]: Restored ID:", c.ID)

	return true
}

// Duration can be passed as pure int, but will be represented in nanoseconds, be explicit about duration time
func TryToConnect(addr string, deadlineDur time.Duration) (*Connection, error) {
	deadline := time.Now().Add(deadlineDur)

	for time.Now().Before(deadline) {
		nc, err := net.DialTimeout(
			"tcp",
			addr,
			500*time.Millisecond,
		)

		if err == nil {
			conn := NewConnection(nc)
			conn.ID = crypto.GenerateID(crypto.CONN)

			fmt.Printf("[TryToConnect]: Connection succeded! To:%v with ID:%v\n", nc.RemoteAddr().String(), conn.ID)

			return conn, nil
		}

		fmt.Println("Connection failed:", err, "- Retring!")
		time.Sleep(400 * time.Millisecond)
	}

	fmt.Println()

	return nil, fmt.Errorf("[TryToConnect]: Connection failed %v", addr)
}
