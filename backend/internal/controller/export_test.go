package controller

// Looking calls looking with the name of a workspace before the data is asked for its
// host, which is not known for the error that it returns, and what it returns once the
// host is known. It is set before an agent connects.
func Looking(c *Controller, looking func(workspace string) (found func(), err error)) {
	c.looking = looking
}
