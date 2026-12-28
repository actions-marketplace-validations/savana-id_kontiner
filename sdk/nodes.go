package sdk

import (
	"context"
	"net/http"
	"net/url"
)

// CordonNode keeps new instances off a node (operator identity only), as
// `kt node cordon` does. Those that run there stay. It is no error when the
// node is cordoned already, and ErrNotFound when there is none.
func (c *Client) CordonNode(ctx context.Context, node string) (*Node, error) {
	return c.nodeAction(ctx, node, "cordon")
}

// UncordonNode lets new instances on a node again (operator identity only),
// as `kt node uncordon` does. It also ends a drain; what has moved away does
// not come back by itself. A fenced node takes none until it is unfenced. It
// is no error when the node is not cordoned, and ErrNotFound when there is
// none.
func (c *Client) UncordonNode(ctx context.Context, node string) (*Node, error) {
	return c.nodeAction(ctx, node, "uncordon")
}

func (c *Client) nodeAction(ctx context.Context, node, action string) (*Node, error) {
	var n Node
	if err := c.do(ctx, http.MethodPost, "/api/"+APIVersion+"/nodes/"+url.PathEscape(node)+"/"+action, nil, nil, &n); err != nil {
		return nil, err
	}
	return &n, nil
}
