package main

import (
	"bufio"
	"cmp"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// A builder is a droplet with Docker that runs the tests in containers, one
// for each of its CPUs. Every run uses the builders there are and makes more
// only when its work is worth them. What the runs share is on the builder, in
// ~/e2e:
//
//	use.lock   held shared by every run that uses the builder, and alone by
//	           whoever deletes it
//	used       changed when a run comes or goes
//	slots/<n>  each held by the test that runs in that slot
//	slots/door held by the one test that looks for a free slot
//	runs/<id>  what a run copied there, for one session of it
//
// A lock ends with the ssh session that holds it, so a run that was killed
// leaves nothing locked, and its session cleans up after it. The builder can
// notice minutes after the run that a session has ended, and the run may have
// taken the builder again by then, so each session has an id of its own and
// removes only what carries it.

const (
	// builderTag is on every builder, beside ownTag.
	builderTag = ownTag + "-builder"
	// builderCPUs is the number of CPUs of builderSizes. As many containers at
	// once do 91 to 97% of the most that a builder can do; with twice as many
	// each test takes twice as long.
	builderCPUs = 16
	// warm is how many builders a run leaves for the next one.
	warm = 2
	// idleAfter is how long a builder may wait for the next run.
	idleAfter = 30 * time.Minute
	// reapEvery is how often tend-e2e-reap.timer looks for idle builders.
	reapEvery = 15 * time.Minute
	// takeFor is how old a builder may be when a run takes it. A run takes far
	// less than the time from then to foreignFor, so what is older than that is
	// in no use, whatever machine made it.
	takeFor, foreignFor = 6 * time.Hour, 12 * time.Hour
)

// builderSizes are the droplet sizes to try for a builder.
var builderSizes = []string{"c-16", "c2-16vcpu-32gb", "c-16-intel"}

func (d droplet) builder() bool { return d.own() && slices.Contains(d.Tags, builderTag) }

// builderData is what cloud-init does at a builder's first boot. Sixteen tests
// log in at once, which sshd takes for an attack by default, and an answer from
// a caller that went away must not be waited for. Ubuntu's containers install
// from DigitalOcean's mirror, as its droplets do: one address in twelve of
// Ubuntu's own gives so little that a test took 25 minutes.
func (l login) builderData() (string, error) {
	base, err := l.userData("ubuntu-24-04")
	return base + `  - path: /etc/ssh/sshd_config.d/10-e2e.conf
    content: |
      MaxStartups 200
      ClientAliveInterval 15
      ClientAliveCountMax 8
package_update: true
packages: [docker.io, docker-buildx]
runcmd:
  - systemctl restart ssh
  - usermod -aG docker dev
  - "for i in ` + strings.Join(supported(true), " ") + `; do docker pull -q $i & done; wait"
  - |
    for i in $(docker image ls --format '{{.Repository}}:{{.Tag}}' ubuntu); do
      docker build -q -t $i - <<EOF
    FROM $i
    RUN sed -Ei 's/(archive|security)[.]ubuntu[.]com/mirrors.digitalocean.com/' \$(grep -rlE '(archive|security)[.]ubuntu[.]com' /etc/apt)
    EOF
    done
`, err
}

// builder is a builder that this run uses.
type builder struct {
	*machine
	// id names this use of the builder there.
	id string
	// made is set when this run made the builder, broken when it then did not
	// come up.
	made, broken bool
	// session holds use.lock until its input is closed.
	session *exec.Cmd
	input   io.Closer
	ended   chan struct{}
	cpus    int
}

// offers lets one run at a time look for builders and make them, so that runs
// that start together use the same ones.
type offers struct {
	mu     sync.Mutex
	asking int
	lock   *os.File
	found  []droplet
}

// lockBuilders waits until no other run on this machine takes, makes or
// deletes a builder.
func lockBuilders() (*os.File, error) {
	dir, err := cacheDir("builders")
	if err != nil {
		return nil, err
	}
	return claim(dir, true)
}

// builder finds a builder that this run does not use yet, or makes one.
func (c *cloud) builder(ctx context.Context, name string) (host, error) {
	o := &c.offers
	o.mu.Lock()
	if o.asking == 0 {
		lock, err := lockBuilders()
		if err == nil {
			if o.found, err = c.free(ctx); err != nil {
				lock.Close()
			}
		}
		if err != nil {
			o.mu.Unlock()
			return nil, err
		}
		o.lock = lock
	}
	o.asking++
	var d droplet
	found := len(o.found) > 0
	if found {
		d, o.found = o.found[0], o.found[1:]
	}
	o.mu.Unlock()
	defer func() {
		o.mu.Lock()
		if o.asking--; o.asking == 0 {
			o.lock.Close()
		}
		o.mu.Unlock()
	}()
	if !found {
		// Not through c.making: other runs wait for the lock meanwhile.
		userData, err := c.login.builderData()
		if err != nil {
			return nil, err
		}
		if d, err = create(c.id+"-"+name, "ubuntu-24-04", builderTag, c.key, userData, builderSizes); err != nil {
			return nil, err
		}
	}
	b := &builder{machine: c.add(d, name), id: c.id + "-" + name, made: !found}
	c.mu.Lock()
	c.builders[d.ID] = b
	c.mu.Unlock()
	return b, nil
}

// free lists the builders that this run does not use yet, the least busy one
// first. One that is still being made is as good as one without work.
func (c *cloud) free(ctx context.Context) ([]droplet, error) {
	all, err := droplets(builderTag)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	all = slices.DeleteFunc(all, func(d droplet) bool { return c.machines[d.ID] != nil || time.Since(d.Created) > takeFor })
	c.mu.Unlock()
	busy := map[int]float64{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, d := range all {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			out, err := c.login.ssh(ctx, d.address(), os.DevNull, "echo $(pgrep -c e2e.test) $(ls e2e/runs 2>/dev/null | wc -l)").Output()
			tests, runs := 0, 0
			if _, scanErr := fmt.Sscan(string(out), &tests, &runs); scanErr != nil || err != nil {
				if time.Since(d.Created) > bootLimit {
					return // reap deletes it
				}
				tests = 0
			}
			mu.Lock()
			defer mu.Unlock()
			// Runs that start together take different ones.
			busy[d.ID] = float64(tests+runs) + rand.Float64()/2
			if err != nil {
				busy[d.ID] += 0.5 // it is not ready
			}
		})
	}
	wg.Wait()
	all = slices.DeleteFunc(all, func(d droplet) bool { _, ok := busy[d.ID]; return !ok })
	slices.SortFunc(all, func(a, b droplet) int { return cmp.Compare(busy[a.ID], busy[b.ID]) })
	return all, nil
}

func (b *builder) slots() int { return b.cpus }

func (b *builder) ours() bool { return b.made }

// use is the session of a run on a builder. It lasts until its input ends,
// which it does with the run, however that ends. Then it removes what the run
// has there. First the program goes, so that no test starts any more. reap holds
// the lock for a moment to see whether the builder is idle.
const use = `mkdir -p e2e/slots e2e/runs && cd e2e && exec 8>use.lock && flock -s -w 5 8 || { echo it is being deleted; exit 1; }
mkdir -p runs/$run; touch used; nproc
cat >/dev/null
rm -rf runs/$run/bin; pkill -KILL -f "^$HOME/e2e/runs/$run/bin/"
for i in 1 2 3; do docker ps -aq --filter label=tend-e2e-run=$run | xargs -r docker rm -fv; sleep 0.5; done >/dev/null 2>&1
rm -rf runs/$run; touch used`

// boot waits until the builder is ready, claims it for the run and copies the
// build there.
func (b *builder) boot(ctx context.Context) error {
	if err := b.machine.boot(ctx); err != nil {
		b.broken = b.made && ctx.Err() == nil
		return err
	}
	c := b.cloud
	session := c.login.ssh(context.Background(), b.address, b.knownHosts, "run="+b.id+"\n"+use)
	session.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // a Ctrl-C ends the run, and the run ends this
	input, err := session.StdinPipe()
	if err != nil {
		return err
	}
	output, err := session.StdoutPipe()
	if err != nil {
		return err
	}
	if err := session.Start(); err != nil {
		return err
	}
	said, _ := bufio.NewReader(output).ReadString('\n')
	b.session, b.input, b.ended = session, input, make(chan struct{})
	go func() {
		session.Wait()
		b.lose(errGone)
		close(b.ended)
	}()
	if b.cpus, err = strconv.Atoi(strings.TrimSpace(said)); err != nil {
		return fmt.Errorf("use builder %s: %s", b.name(), cmp.Or(strings.TrimSpace(said), "it does not answer"))
	}
	packed, err := c.build.packed()
	if err != nil {
		return err
	}
	in, err := os.Open(packed)
	if err != nil {
		return err
	}
	defer in.Close()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	ctx, done := b.within(ctx)
	defer done()
	send := c.login.ssh(ctx, b.address, b.knownHosts, "tar -xzC e2e/runs/"+b.id)
	send.Stdin = in
	if out, err := send.CombinedOutput(); err != nil {
		return fmt.Errorf("copy the build to %s: %w: %s", b.name(), err, out)
	}
	return nil
}

// packed is the build in one file, made the first time.
func (b *build) packed() (string, error) {
	b.pack.Do(func() {
		file := filepath.Join(b.dir, "build.tar.gz")
		var out *os.File
		if out, b.packErr = os.Create(file); b.packErr != nil {
			return
		}
		defer out.Close()
		zip, _ := gzip.NewWriterLevel(out, gzip.BestSpeed)
		tar := exec.Command("tar", "-cC", b.dir, "bin", "src")
		tar.Stdout = zip
		b.packErr = errors.Join(tar.Run(), zip.Close())
	})
	return filepath.Join(b.dir, "build.tar.gz"), b.packErr
}

// inSlot runs a test on a builder once one of its slots is free, which another
// run may have. One test at a time looks for a slot, and the others wait at the
// door. The slot is the shell's, not the test's: what the test leaves running
// does not keep it.
const inSlot = `cd e2e/runs/$run/src/e2e || exit 254
from=${EPOCHREALTIME/./} slot=
exec 8>$HOME/e2e/slots/door; flock 8
until [ -n "$slot" ]; do
  for i in $(seq $(nproc)); do exec 9>$HOME/e2e/slots/$i; if flock -n 9; then slot=$i; break; fi; done
  [ -n "$slot" ] || sleep 0.2
done
exec 8>&-
echo "waited $((${EPOCHREALTIME/./} - from)) us for slot $slot"
TEND_E2E=1 TEND_E2E_IMAGES=$image TEND_E2E_BUILD=$HOME/e2e/runs/$run/bin TEND_E2E_RUN=$run \
  $HOME/e2e/runs/$run/bin/e2e.test -test.v -test.count=1 -test.timeout=$limit -test.run="^$test\$" 9>&-`

var waited = regexp.MustCompile(`(?m)^waited (\d+) us for slot`)

// test runs one test in a container on the builder.
func (b *builder) test(ctx context.Context, j *job, log string) verdict {
	ctx, done := b.within(ctx)
	defer done()
	out, err := os.Create(log)
	if err != nil {
		return verdict{how: failed, why: err.Error()}
	}
	defer out.Close()
	cmd := b.cloud.login.ssh(ctx, b.address, b.knownHosts, fmt.Sprintf("run=%s image=%s test=%s limit=%s\n%s",
		b.id, quote(j.image), quote(j.test), testLimit, inSlot))
	cmd.Stdout, cmd.Stderr = out, out
	start := time.Now()
	err = cmd.Run()
	v := verdict{took: time.Since(start)}
	printed, readErr := os.ReadFile(log)
	if readErr != nil {
		v.how, v.why = failed, readErr.Error()
		return v
	}
	if m := waited.FindSubmatch(printed); m != nil {
		us, _ := strconv.Atoi(string(m[1]))
		v.waited = time.Duration(us) * time.Microsecond
		v.took -= v.waited
	}
	// No test ends with one of these.
	if ee, ok := errors.AsType[*exec.ExitError](err); ok {
		switch ee.ExitCode() {
		case 255: // ssh's own
			v.how, v.why = lost, "the connection to its builder ended"
			return v
		case 254: // inSlot's
			v.how, v.why = lost, "what the run copied to its builder is gone"
			return v
		}
	}
	v.how, v.why = judge(j.test, string(printed), err)
	return v
}

// destroy leaves the builder to other runs, and deletes it when there are
// enough of them or it is of no use to any.
func (b *builder) destroy() {
	c := b.cloud
	b.leave()
	c.mu.Lock()
	delete(c.machines, b.droplet.ID)
	delete(c.builders, b.droplet.ID)
	c.mu.Unlock()
	if err := b.spare(); err != nil {
		fmt.Printf("%v; e2e reap deletes it later\n", err)
	}
}

// leave ends the run's session, once what the run has on the builder is gone.
func (b *builder) leave() {
	if b.session == nil {
		return
	}
	b.input.Close()
	select {
	case <-b.ended:
	case <-time.After(time.Minute):
		b.session.Process.Kill()
	}
}

func (b *builder) spare() error {
	lock, err := lockBuilders()
	if err != nil {
		return err
	}
	defer lock.Close()
	all, err := droplets(builderTag)
	if err != nil {
		return err
	}
	// As listed, it has its address.
	i := slices.IndexFunc(all, func(d droplet) bool { return d.ID == b.droplet.ID })
	switch {
	case i < 0: // it is gone
	case b.broken:
		// There may be no way in, to ask whether it is in use.
		err = destroy(all[i])
	case len(all) > warm:
		_, err = b.cloud.login.retire(all[i], 0)
	}
	return err
}

// leaveBuilders gives up the builders that the run still has.
func (c *cloud) leaveBuilders() {
	c.mu.Lock()
	have := slices.Collect(maps.Values(c.builders))
	c.mu.Unlock()
	var wg sync.WaitGroup
	for _, b := range have {
		wg.Go(b.destroy)
	}
	wg.Wait()
}

// alone takes the lock of a builder that no run uses, says for how many
// seconds none did, or that none ever has, and keeps the lock until its input
// ends.
const alone = `mkdir -p e2e && cd e2e && exec 8>use.lock && flock -n 8 || { echo used; exit; }
[ -e used ] && echo free $(($(date +%s) - $(stat -c %Y used))) || echo new
cat >/dev/null`

// retire deletes a builder that no run uses and none has used for idle, and
// reports whether it did. No run can begin to use it meanwhile.
func (l login) retire(d droplet, idle time.Duration) (bool, error) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := l.ssh(ctx, d.address(), os.DevNull, alone)
	var problems strings.Builder
	cmd.Stderr = &problems
	input, err := cmd.StdinPipe()
	if err != nil {
		return false, err
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		return false, err
	}
	if err := cmd.Start(); err != nil {
		return false, err
	}
	defer cmd.Wait()
	defer input.Close()
	// Only the answer has a limit: the lock must last until the builder is gone.
	limit := time.AfterFunc(answerIn, cancel)
	said, _ := bufio.NewReader(output).ReadString('\n')
	if !limit.Stop() {
		said = ""
	}
	var unused time.Duration
	switch state, seconds, _ := strings.Cut(strings.TrimSpace(said), " "); state {
	case "used":
		return false, nil
	case "new":
		unused = time.Since(d.Created)
		// Its maker may be about to use it.
		idle = max(idle, idleAfter)
	case "free":
		n, err := strconv.Atoi(seconds)
		if err != nil {
			return false, err
		}
		unused = time.Duration(n) * time.Second
	default:
		input.Close()
		cmd.Wait() // only then has it said why
		return false, fmt.Errorf("builder %s: %w: %s", d.Name, errSilent, strings.TrimSpace(problems.String()))
	}
	if unused < idle {
		return false, nil
	}
	err = destroy(d)
	cancel() // a droplet that is gone does not end the session
	return true, err
}

var errSilent = errors.New("it does not answer")

// answerIn is how long a builder may take to say whether it is in use.
var answerIn = 30 * time.Second

// askAgain is how long reap waits for a builder that does not answer, three
// times.
var askAgain = 20 * time.Second

// reapBuilders deletes the builders among all that no run has used for a while.
func reapBuilders(all []droplet, now time.Time) error {
	all = slices.DeleteFunc(slices.Clone(all), func(d droplet) bool { return !d.builder() || now.Sub(d.Created) < idleAfter })
	if len(all) == 0 {
		return nil
	}
	l, err := newLogin()
	if err != nil {
		return err
	}
	var problems []error
	for _, d := range all {
		// One that knows another key is likely another machine's, whose runs may
		// use it until it is old.
		foreign := func(err error) bool { return strings.Contains(err.Error(), "Permission denied") }
		gone, err := l.retire(d, idleAfter)
		for try := 0; try < 3 && errors.Is(err, errSilent) && !foreign(err); try++ {
			time.Sleep(askAgain)
			gone, err = l.retire(d, idleAfter)
		}
		// One that is silent for so long is broken: a run gives it up after 30
		// seconds.
		if errors.Is(err, errSilent) && (!foreign(err) || now.Sub(d.Created) >= foreignFor) {
			gone, err = true, destroy(d)
		}
		switch {
		case err != nil:
			problems = append(problems, err)
		case gone:
			fmt.Printf("deleted builder %s, which no run used\n", d.Name)
		default:
			fmt.Printf("builder %s is in use, or was a short time ago\n", d.Name)
		}
	}
	return errors.Join(problems...)
}

// quote quotes s for the shell.
func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
