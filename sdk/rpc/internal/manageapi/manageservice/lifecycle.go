package manageservice

// This small adapter is handwritten beside Kitex output to retain the
// underlying closer. The generated client interface only exposes RPC methods.
import (
	"errors"
	"io"

	"github.com/cloudwego/kitex/client"
)

func NewManagedClient(service string, opts ...client.Option) (Client, io.Closer, error) {
	options := append([]client.Option{client.WithDestService(service)}, opts...)
	kc, err := client.NewClient(serviceInfoForClient(), options...)
	if err != nil {
		return nil, nil, err
	}
	closer, ok := kc.(io.Closer)
	if !ok {
		return nil, nil, errors.New("kitex client does not expose Close")
	}
	return &kManageServiceClient{kClient: newServiceClient(kc)}, closer, nil
}
