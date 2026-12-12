package apiclient

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/improbable-eng/grpc-web/go/grpcweb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// TestGRPCWebProxy_ClientStreaming verifies that the gRPC-Web proxy forwards every
// message of a client-streaming call, not only the first one (see #22396).
func TestGRPCWebProxy_ClientStreaming(t *testing.T) {
	backend := grpc.NewServer(
		grpc.ForceServerCodec(&noopCodec{}),
		grpc.UnknownServiceHandler(func(_ any, stream grpc.ServerStream) error {
			var received []string
			for {
				msg := make([]byte, 0)
				err := stream.RecvMsg(&msg)
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					return err
				}
				received = append(received, string(msg))
			}
			return stream.SendMsg([]byte(strconv.Itoa(len(received)) + ":" + strings.Join(received, ",")))
		}),
	)
	defer backend.Stop()
	srv := httptest.NewServer(grpcweb.WrapServer(backend))
	defer srv.Close()

	c := &client{
		ServerAddr: strings.TrimPrefix(srv.URL, "http://"),
		PlainText:  true,
		GRPCWeb:    true,
		proxyMutex: &sync.Mutex{},
		httpClient: &http.Client{},
	}
	ctx := t.Context()
	addr, closer, err := c.useGRPCProxy(ctx)
	require.NoError(t, err)
	defer closer.Close()

	conn, err := grpc.NewClient("unix://"+addr.String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer conn.Close()

	stream, err := conn.NewStream(ctx, &grpc.StreamDesc{ClientStreams: true, ServerStreams: true}, "/test.Service/Upload", grpc.ForceCodec(&noopCodec{}))
	require.NoError(t, err)
	for _, part := range []string{"header", "chunk1", "chunk2"} {
		require.NoError(t, stream.SendMsg([]byte(part)))
	}
	require.NoError(t, stream.CloseSend())

	var resp []byte
	require.NoError(t, stream.RecvMsg(&resp))
	assert.Equal(t, "3:header,chunk1,chunk2", string(resp))

	err = stream.RecvMsg(&resp)
	require.ErrorIs(t, err, io.EOF)
}

// framed returns msgs encoded as consecutive gRPC-Web data frames.
func framed(msgs ...string) []byte {
	var buf bytes.Buffer
	for _, msg := range msgs {
		writeFrame(&buf, []byte(msg))
	}
	return buf.Bytes()
}

func TestWriteFrame(t *testing.T) {
	var buf bytes.Buffer
	writeFrame(&buf, []byte("ab"))
	writeFrame(&buf, nil)
	writeFrame(&buf, []byte("xyz"))
	assert.Equal(t, []byte{
		0, 0, 0, 0, 2, 'a', 'b',
		0, 0, 0, 0, 0,
		0, 0, 0, 0, 3, 'x', 'y', 'z',
	}, buf.Bytes())
}
