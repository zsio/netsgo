package server

import (
	"bytes"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestServerExposeStopAndDeleteCloseEstablishedConnections(t *testing.T) {
	s := newUnifiedE2ETestServer(t)
	handler := s.newHTTPHandler()
	front := newIPv4HTTPTestServer(t, handler)
	defer front.Close()
	token := loginAdminTokenLocal(t, handler, "admin", "password123")
	client := startUnifiedE2EClient(t, s, front.URL, "install-closeout-target")
	clientID := waitForUnifiedE2EClientReady(t, s, client)
	echoHost, echoPort := startTestTCPEchoService(t)

	wsEcho := newIPv4HTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upgrader := websocket.Upgrader{}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		for {
			kind, data, err := conn.ReadMessage()
			if err != nil || conn.WriteMessage(kind, data) != nil {
				return
			}
		}
	}))
	defer wsEcho.Close()
	wsAddr := wsEcho.Listener.Addr().(*net.TCPAddr)

	tcpIngress := func(port int) string {
		return fmt.Sprintf(`"type":"tcp_listen","config":{"bind_ip":"127.0.0.1","port":%d,"allowed_source_cidrs":["127.0.0.0/8"]}`, port)
	}
	tcpTarget := func(host string, port int) string {
		return fmt.Sprintf(`"type":"tcp_service","config":{"ip":%q,"port":%d}`, host, port)
	}
	create := func(t *testing.T, name, ingress, target string) string {
		t.Helper()
		body := fmt.Sprintf(`{"name":%q,"topology":"server_expose","ingress":{"location":"server",%s},"target":{"location":"client","client_id":%q,%s},"transport_policy":"server_relay_only","confirm_no_auth_risk":true}`, name, ingress, clientID, target)
		resp := doMuxRequest(t, handler, http.MethodPost, "/api/tunnels", token, []byte(body))
		if resp.Code != http.StatusCreated {
			t.Fatalf("create %s: status=%d body=%s", name, resp.Code, resp.Body)
		}
		var tunnel tunnelSpecAPI
		if err := mustDecodeJSON(t, resp.Body, &tunnel); err != nil {
			t.Fatal(err)
		}
		waitForUnifiedTunnelRuntimeState(t, s, token, tunnel.ID, tunnelRuntimeStateActive)
		return tunnel.ID
	}

	unaffectedPort := reserveTCPPort(t)
	create(t, "unaffected", tcpIngress(unaffectedPort), tcpTarget(echoHost, echoPort))
	unaffected := dialUnifiedTCP(t, unaffectedPort)
	defer mustClose(t, unaffected)
	assertConnEchoExact(t, unaffected, []byte("before"))

	for _, action := range []string{"stop", "delete"} {
		mutate := func(t *testing.T, id string) {
			t.Helper()
			method, path, status := http.MethodDelete, "/api/tunnels/"+id, http.StatusNoContent
			if action == "stop" {
				method, path, status = http.MethodPut, path+"/stop", http.StatusOK
			}
			if resp := doMuxRequest(t, handler, method, path, token, nil); resp.Code != status {
				t.Fatalf("%s: status=%d body=%s", action, resp.Code, resp.Body)
			}
		}
		assertClosed := func(t *testing.T, conn net.Conn) {
			t.Helper()
			mustSetReadDeadline(t, conn, time.Now().Add(3*time.Second))
			if n, err := conn.Read(make([]byte, 1)); n != 0 || err == nil {
				t.Fatalf("expected connection closure, got %d bytes and %v", n, err)
			} else if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
				t.Fatalf("connection stayed open after %s: %v", action, err)
			}
			assertConnEchoExact(t, unaffected, []byte("after "+action))
		}

		t.Run("tcp/"+action, func(t *testing.T) {
			port := reserveTCPPort(t)
			id := create(t, "tcp-"+action, tcpIngress(port), tcpTarget(echoHost, echoPort))
			conn := dialUnifiedTCP(t, port)
			defer mustClose(t, conn)
			assertConnEchoExact(t, conn, []byte("before"))
			mutate(t, id)
			assertClosed(t, conn)
		})

		t.Run("socks5/"+action, func(t *testing.T) {
			port := reserveTCPPort(t)
			ingress := fmt.Sprintf(`"type":"socks5_listen","config":{"bind_ip":"127.0.0.1","port":%d,"allowed_source_cidrs":["127.0.0.0/8"],"auth":{"type":"none"}}`, port)
			target := fmt.Sprintf(`"type":"socks5_connect_handler","config":{"allowed_target_cidrs":["127.0.0.0/8"],"allowed_target_ports":[%d]}`, echoPort)
			id := create(t, "socks5-"+action, ingress, target)
			conn := dialSOCKS5ConnectNoAuth(t, net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), echoHost, echoPort)
			defer mustClose(t, conn)
			assertConnEchoExact(t, conn, []byte("before"))
			mutate(t, id)
			assertClosed(t, conn)
		})

		t.Run("websocket/"+action, func(t *testing.T) {
			host := "websocket-" + action + ".example.test"
			ingress := fmt.Sprintf(`"type":"http_host","config":{"domain":%q,"allowed_source_cidrs":["127.0.0.0/8"]}`, host)
			id := create(t, "websocket-"+action, ingress, tcpTarget(wsAddr.IP.String(), wsAddr.Port))
			url := "ws" + strings.TrimPrefix(front.URL, "http")
			conn, resp, err := websocket.DefaultDialer.Dial(url, http.Header{"Host": {host}})
			if err != nil {
				t.Fatalf("open websocket: %v (response: %v)", err, resp)
			}
			defer mustClose(t, conn)
			mustSetReadDeadline(t, conn, time.Now().Add(3*time.Second))
			message := []byte("before")
			if err := conn.WriteMessage(websocket.BinaryMessage, message); err != nil {
				t.Fatal(err)
			}
			if _, got, err := conn.ReadMessage(); err != nil || !bytes.Equal(got, message) {
				t.Fatalf("websocket echo: %q, %v", got, err)
			}
			mutate(t, id)
			assertClosed(t, conn.UnderlyingConn())
		})
	}
}
