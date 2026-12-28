package resources

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// socketStart starts a unit. systemd does not start a socket while a service of it
// runs, except that a restart takes along one that requires the socket. Any other
// service stops for it, and starts again after. A unit that is no socket just
// starts.
type socketStart struct {
	// former are the services that the socket started with the file that systemd read
	// before, and listened where it did so. They have that open.
	former, listened []string
	// stopped are the units that ran and may have stopped for the socket, first
	// those that start a service.
	stopped []string
	// left are the ones of stopped that only a former service brings. They may stay
	// down when the socket runs without them.
	left []string
}

// newSocketStart comes before anything that makes systemd read the unit's file again:
// after that, systemd no longer tells which services the socket had.
func newSocketStart(c *resource.Ctx, s *SystemdServiceSpec) (*socketStart, error) {
	if !isSocket(s.Name) {
		return &socketStart{}, nil
	}
	props, err := s.properties(c, s.Name, "Accept,Triggers,Listen")
	return &socketStart{former: startedServices(props), listened: listenPorts(props)}, err
}

// run starts or restarts the unit. What stopped for it starts with again.
func (st *socketStart) run(c *resource.Ctx, s *SystemdServiceSpec, verb string) (err error) {
	defer func() {
		if err != nil {
			st.left = nil // no other service took over, so all that stopped is to run again
		}
	}()
	if !isSocket(s.Name) {
		_, err := s.systemctl(c, verb, s.Name)
		return err
	}
	if len(st.stopped) == 0 { // or else systemd has refused the socket already
		if _, err := st.look(c, s); err != nil {
			return err
		}
		if _, err := s.systemctl(c, verb, s.Name); err == nil {
			*st = socketStart{}
			return nil
		} else if resource.Interrupted(err) {
			return err
		}
	}
	// A connection can have started the service since. And when the old file is back,
	// its service can run: the socket was to start another one, elsewhere.
	stop, err := st.look(c, s)
	if err != nil {
		return err
	}
	if len(stop) > 0 {
		c.Logf("stopping %s: %s does not start while its service runs", strings.Join(stop, ", "), s.Name)
	}
	if err := st.stop(c, s, stop); err != nil {
		return err
	}
	if err := startTogether(c, s, append([]string{s.Name}, st.stopped...)); err != nil {
		return err
	}
	_, err = s.systemctl(c, "start", s.Name)
	return err
}

// finish comes after run, whose error it takes, for a socket whose file stays as it is
// now: it starts again what stopped. When something fails, such as a service that does
// not start beside the socket, the socket goes down again for that to run on.
func (st *socketStart) finish(c *resource.Ctx, s *SystemdServiceSpec, err error) error {
	if err == nil {
		err = st.again(c, s)
	}
	if err == nil || len(st.stopped) == 0 {
		return err
	}
	halted := st.halt(c, s)
	return errors.Join(err, halted, st.again(c, s))
}

// again starts what stopped, each on its own: newer systemctl starts none of
// several when it cannot start one. A former service that needs its socket stays
// stopped.
func (st *socketStart) again(c *resource.Ctx, s *SystemdServiceSpec) error {
	errs := []error{startTogether(c, s, st.stopped)}
	for _, unit := range st.stopped {
		c.Logf("starting %s again", unit)
		_, err := s.systemctl(c, "start", unit)
		if err != nil && !resource.Interrupted(err) && slices.Contains(st.left, unit) {
			c.Logf("leaving %s stopped: it does not start now that %s starts another service: %v", unit, s.Name, err)
			_, err = s.systemctl(c, "stop", unit) // one with Restart= would go on trying
			s.systemctl(c, "reset-failed", unit)
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// halt stops the socket, for tend to take back what it changed, and with it what run
// stopped and the services that the socket starts now: a connection can have started
// them since.
func (st *socketStart) halt(c *resource.Ctx, s *SystemdServiceSpec) error {
	halted := haltUnit(c, s)
	if len(st.stopped) == 0 {
		return halted
	}
	st.left = nil // a former service that does not start is an error now
	units := slices.Clone(st.stopped)
	props, err := s.properties(c, s.Name, "Accept,Triggers")
	for _, unit := range startedServices(props) {
		if !slices.Contains(units, unit) {
			units = append(units, unit)
		}
	}
	c.Logf("tend takes back its change to %s: stopping it and %s", s.Name, strings.Join(units, ", "))
	return errors.Join(halted, err, st.stop(c, s, units))
}

// stop stops units, and clears how often the socket and what starts again with it
// have started. systemd allows 5 starts in 10 s, and counts the one that it refused,
// and each that a connection made of a service that fails.
func (st *socketStart) stop(c *resource.Ctx, s *SystemdServiceSpec, units []string) error {
	if len(units) > 0 {
		if _, err := s.systemctl(c, append([]string{"stop"}, units...)...); err != nil {
			return err
		}
	}
	// It fails for a unit that systemd has forgotten, with its count: a socket that
	// does not run and that nothing refers to.
	if _, err := s.systemctl(c, append([]string{"reset-failed", s.Name}, st.stopped...)...); resource.Interrupted(err) {
		return err
	}
	return nil
}

// startTogether starts the sockets and paths among units, when there are more than
// one, as what one transient unit wants. As soon as the first is up, a connection
// can start the service, and systemd would refuse the next. But a service waits for
// what is to start before it, and here all of that is in the queue at once. The
// caller starts each of them again, for its error.
func startTogether(c *resource.Ctx, s *SystemdServiceSpec, units []string) error {
	args := []string{"--quiet", "--no-block", "--collect", "--property=Type=oneshot"}
	var starters []string
	for _, unit := range units {
		if startsService(unit) {
			starters = append(starters, unit)
			args = append(args, "--property=Wants="+strings.ReplaceAll(unit, `\`, `\\`))
		}
	}
	if len(starters) < 2 {
		return nil
	}
	_, err := s.run(c, nil, "systemd-run", append(args, "true")...)
	if err != nil && !resource.Interrupted(err) {
		c.Logf("cannot start %s together: %v", strings.Join(starters, ", "), err)
		return nil
	}
	return err
}

// look returns what has to stop for the socket to start: its services, the former
// ones where it is to listen on a port they have, and the sockets and paths that
// would start them again at once. What runs of these, and of the units that stop with
// them, it adds to stopped.
func (st *socketStart) look(c *resource.Ctx, s *SystemdServiceSpec) (stop []string, err error) {
	var former []string
	if len(st.former) > 0 {
		props, err := s.properties(c, s.Name, "Listen")
		if err != nil {
			return nil, err
		}
		if slices.ContainsFunc(listenPorts(props), func(port string) bool { return slices.Contains(st.listened, port) }) {
			former = st.former
		}
	}
	w := socketWalk{services: slices.Clone(former)}
	if err := w.visit(c, s, s.Name); err != nil {
		return nil, err
	}
	own := slices.Clone(w.ran)
	if err := w.visit(c, s, former...); err != nil {
		return nil, err
	}
	for _, unit := range w.ran {
		if slices.Contains(st.stopped, unit) {
			continue
		}
		st.stopped = startersFirst(st.stopped, unit)
		if !slices.Contains(own, unit) && !startsService(unit) {
			st.left = append(st.left, unit)
		}
	}
	return w.stop, nil
}

// socketWalk goes from a socket to the units that have to do with its start.
type socketWalk struct {
	seen     []string
	services []string // those that a socket starts
	stop     []string // what runs of the services, and of what starts them
	ran      []string // what runs of all
}

// visit looks at the units, and at those that these lead to.
func (w *socketWalk) visit(c *resource.Ctx, s *SystemdServiceSpec, units ...string) error {
	for i := 0; i < len(units); i++ {
		unit := units[i]
		if slices.Contains(w.seen, unit) {
			continue
		}
		w.seen = append(w.seen, unit)
		props, err := s.properties(c, unit, "ActiveState,Type,Accept,Triggers,TriggeredBy,RequiredBy,RequisiteOf,BoundBy,ConsistsOf,PropagatesStopTo")
		if err != nil {
			return err
		}
		service := slices.Contains(w.services, unit)
		down := props["ActiveState"] == "inactive" || props["ActiveState"] == "failed"
		if unit != s.Name && !down && (service || startsService(unit)) {
			w.stop = startersFirst(w.stop, unit)
		}
		if unit != s.Name && unitUp(props) {
			w.ran = startersFirst(w.ran, unit)
		}
		next := slices.DeleteFunc(showList(props["TriggeredBy"]), func(by string) bool { return !startsService(by) })
		if isSocket(unit) {
			started := startedServices(props)
			w.services = append(w.services, started...)
			next = append(next, started...)
		}
		if !service || !down { // these stop when the unit does
			for _, name := range []string{"RequiredBy", "RequisiteOf", "BoundBy", "ConsistsOf", "PropagatesStopTo"} {
				next = append(next, showList(props[name])...)
			}
		}
		units = slices.Concat(units, next)
	}
	return nil
}

func isSocket(unit string) bool { return filepath.Ext(unit) == ".socket" }

// startsService reports whether the unit is one that starts its service again as
// soon as that stops: a socket with a connection that waits, or a path whose file is
// there.
func startsService(unit string) bool { return isSocket(unit) || filepath.Ext(unit) == ".path" }

// startersFirst adds a unit to a list of those that stop or start in its order: what
// starts a service comes before it.
func startersFirst(list []string, unit string) []string {
	if startsService(unit) {
		return slices.Insert(list, 0, unit)
	}
	return append(list, unit)
}

// startedServices returns the services that a socket with these properties starts.
// With Accept, an instance serves one connection, such as the one tend came
// through: it does not have the socket, and does not keep it from starting.
func startedServices(props map[string]string) []string {
	return slices.DeleteFunc(showList(props["Triggers"]), func(unit string) bool {
		return props["Accept"] == "yes" && strings.Contains(unit, "@")
	})
}

// listenPorts returns where a socket with these properties listens, each with its
// type: the port of an address, since a socket on that port of all addresses keeps
// out one on a single address, and a path or a name as it is.
func listenPorts(props map[string]string) []string {
	ports := strings.Split(props["Listen"], "\n")
	for i, addr := range ports {
		if colon := strings.LastIndex(addr, ":"); colon >= 0 && !strings.ContainsAny(addr[:1], "/@") {
			ports[i] = addr[colon:]
		}
	}
	return ports
}
