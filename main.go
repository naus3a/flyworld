// flyworld — a 2D arena for flybrain, with a live browser editor.
//
// flyworld starts flybrain as a child process and talks to it over pipes:
//
//	world -> brain stdin:  "stim <selector> <hz>"  (senses)
//	brain -> world stdout: "W <t> <group> <n>"     (motor readout, every window)
//
// Each brain window advances the world by the same amount of time, so the
// world runs on the brain's clock: if the brain is slow, the world is too.
//
// Coordinates are millimetres, y up, heading in radians (0 = +x, CCW positive).
package main

import (
	"bufio"
	"embed"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"math/rand"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

//go:embed index.html
var static embed.FS

type Obj struct {
	ID      int     `json:"id"`
	Type    string  `json:"type"` // light | odor | sugar | bitter
	X       float64 `json:"x"`
	Y       float64 `json:"y"`
	R       float64 `json:"r"`                 // light/odor: reach; sugar/bitter: patch radius
	S       float64 `json:"s"`                 // strength, ~1 = normal
	Channel string  `json:"channel,omitempty"` // odor: ORN type it excites, e.g. ORN_DM1
}

// Wall is a line segment the fly cannot walk through.
type Wall struct {
	ID int     `json:"id"`
	X1 float64 `json:"x1"`
	Y1 float64 `json:"y1"`
	X2 float64 `json:"x2"`
	Y2 float64 `json:"y2"`
}

type Fly struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
	H float64 `json:"h"`
}

type Scene struct {
	W       float64            `json:"w"`
	H       float64            `json:"h"`
	Fly     Fly                `json:"fly"`
	Objects []Obj              `json:"objects"`
	Walls   []Wall             `json:"walls,omitempty"`      // interior walls, drawn in the browser
	Border  *bool              `json:"border,omitempty"`     // nil or true: arena edges are walls; false: the world wraps
	Consume *bool              `json:"consume,omitempty"`    // nil or true: eating shrinks a sugar patch until it is gone
	Thresh  map[string]int     `json:"thresholds,omitempty"` // per motor group, edited in the browser
	Body    map[string]float64 `json:"body,omitempty"`       // body parameters, edited in the browser
}

// border reports whether the arena edges are solid. With no border the world is
// a torus: walk off one side and come back on the other.
func (w *World) border() bool { return w.sc.Border == nil || *w.sc.Border }

// consume reports whether sugar is finite.
func (w *World) consume() bool { return w.sc.Consume == nil || *w.sc.Consume }

// dxy is the vector from a to b, taking the short way round when the world wraps.
func (w *World) dxy(ax, ay, bx, by float64) (float64, float64) {
	dx, dy := bx-ax, by-ay
	if !w.border() {
		if dx > w.sc.W/2 {
			dx -= w.sc.W
		} else if dx < -w.sc.W/2 {
			dx += w.sc.W
		}
		if dy > w.sc.H/2 {
			dy -= w.sc.H
		} else if dy < -w.sc.H/2 {
			dy += w.sc.H
		}
	}
	return dx, dy
}

// Motor readout groups (selectors use flybrain's "a&b" = a AND b).
// Override any of them with -group name=selector; the connectome, not the
// literature, decides which neurons a given stimulus actually reaches.
var groups = [][2]string{
	{"turnL", "DNa02&left"},
	{"turnR", "DNa02&right"},
	{"back", "DNg15"}, // the strongest head-touch descending output in this connectome

	{"flee", "DNp01"},
	{"eat", "ingestion_motor|proboscis_motor"},
	// Internal state, shown separately in the panel. Not used by the body.
	{"reward", `\bPAM`},     // reward dopamine
	{"punish", `PPL1|PPL2`}, // punishment dopamine
	{"arousal", `\bOA-`},    // octopamine: arousal / invigoration
	{"avoid", `\bMBON`},     // mushroom body output: learned valence
}

type World struct {
	mu      sync.Mutex
	sc      Scene
	fly     Fly
	t       float64
	omega   float64    // current turn rate, rad/s
	prevD   [2]float64 // wall distance per eye last tick (looming)
	motor   map[string]int
	gsize   map[string]int // neurons per watch group, parsed from the brain's log
	sense   map[string]int // rate currently applied per selector
	brain   io.Writer
	memFile string
	clients map[chan []byte]bool

	speed, turnGain, wander float64
	turnSign                float64
	loomGain, lightGain     float64
	adaptTau, adaptTonic    float64
	base                    map[string]float64 // adapting baseline per selector
	force                   map[string]*forced
	holdMs                  float64
	holdLeft, holdV         float64
	logTick                 bool
}

func main() {
	addr := flag.String("addr", "localhost:8080", "web editor address")
	scenePath := flag.String("scene", "scene.json", "scene file (created on save)")
	brainPath := flag.String("brain", "", "flybrain executable (default: next to flyworld, ../flybrain/flybrain, or $PATH)")
	memory := flag.String("memory", "", "pass -memory to flybrain: learned memories persist across runs")
	window := flag.Int("window", 50, "brain readout window = world tick, ms")
	extra := flag.String("brain-args", "", "extra flybrain flags, space separated")
	speed := flag.Float64("speed", 10, "walking speed, mm/s (real flies: ~10-20)")
	turnGain := flag.Float64("turn-gain", 0.4, "rad/s per spike of DNa02 left-right difference per window")
	turnSign := flag.Float64("turn-sign", 1, "+1: left DNa02 turns left; -1 flips it")
	wander := flag.Float64("wander", 0.8, "random turning, rad/s (real flies meander)")
	loomGain := flag.Float64("loom-gain", 300, "Hz per 1/s of inverse time-to-contact into LPLC2")
	lightGain := flag.Float64("light-gain", 120, "Hz at a lamp's centre into the ocelli")
	thEat := flag.Int("eat-th", 20, "spikes per window of ingestion/proboscis motor before the fly stops to eat")
	thBack := flag.Int("back-th", 25, "spikes per window of the back group before the fly reverses")
	thFlee := flag.Int("flee-th", 15, "spikes per window of the flee group before the fly bolts")
	eatShrink := flag.Float64("eat-shrink", 0.002, "mm of sugar radius eaten per spike per window above the eat threshold")
	fleeSpeed := flag.Float64("flee-speed", 3, "body speed during an escape, in units of -speed: positive sprints forward, negative retreats")
	hold := flag.Float64("hold", 250, "once escaping or backing up, keep doing it for this long, ms (actions are ballistic, not re-decided every window)")
	adaptTau := flag.Float64("adapt-tau", 400, "sensory adaptation time constant, ms (0 = no adaptation)")
	adaptTonic := flag.Float64("adapt-tonic", 0.2, "fraction of a steady stimulus that survives adaptation")
	var regroup multi
	flag.Var(&regroup, "group", "name=selector, override or add a motor readout group (repeatable)")
	logTick := flag.Bool("log", false, "print each tick: time, position, motor counts, non-zero senses")
	flag.Parse()

	w := &World{motor: map[string]int{}, gsize: map[string]int{}, sense: map[string]int{}, base: map[string]float64{},
		force: map[string]*forced{}, clients: map[chan []byte]bool{},
		speed: *speed, turnGain: *turnGain, turnSign: *turnSign, wander: *wander,
		loomGain: *loomGain, lightGain: *lightGain,
		holdMs:   *hold,
		adaptTau: *adaptTau, adaptTonic: *adaptTonic, logTick: *logTick}
	for _, g := range regroup {
		k := strings.Index(g, "=")
		if k < 1 {
			log.Fatalf("-group wants name=selector, got %q", g)
		}
		name, sel, found := g[:k], g[k+1:], false
		for i := range groups {
			if groups[i][0] == name {
				groups[i][1], found = sel, true
			}
		}
		if !found {
			groups = append(groups, [2]string{name, sel})
		}
	}

	w.sc = defaultScene()
	if f, err := os.ReadFile(*scenePath); err == nil {
		if err := json.Unmarshal(f, &w.sc); err != nil {
			log.Fatalf("%s: %v", *scenePath, err)
		}
		log.Printf("loaded %s", *scenePath)
	}
	if w.sc.Thresh == nil {
		w.sc.Thresh = map[string]int{}
	}
	for k, v := range map[string]int{"eat": *thEat, "back": *thBack, "flee": *thFlee} {
		if _, ok := w.sc.Thresh[k]; !ok { // the scene wins; flags are only defaults
			w.sc.Thresh[k] = v
		}
	}
	if w.sc.Body == nil {
		w.sc.Body = map[string]float64{}
	}
	if _, ok := w.sc.Body["flee_speed"]; !ok {
		w.sc.Body["flee_speed"] = *fleeSpeed
	}
	if _, ok := w.sc.Body["eat_shrink"]; !ok {
		w.sc.Body["eat_shrink"] = *eatShrink
	}
	w.fly = w.sc.Fly

	// start the brain
	bp := *brainPath
	if bp == "" {
		bp = findBrain()
	}
	args := []string{"-live", "-q", "-learn", "-window", strconv.Itoa(*window)}
	for _, g := range groups {
		args = append(args, "-watch", g[0]+"="+g[1])
	}
	if *memory != "" {
		args = append(args, "-memory", *memory)
	}
	args = append(args, strings.Fields(*extra)...)
	cmd := exec.Command(bp, args...)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		log.Fatal(err)
	}
	go func() { // pass brain logs through, minus the per-tick stim echoes
		sc := bufio.NewScanner(stderr)
		for sc.Scan() {
			line := sc.Text()
			var name string
			var n int
			if _, err := fmt.Sscanf(line, "# watch %s -> %d neurons", &name, &n); err == nil {
				w.mu.Lock()
				w.gsize[name] = n // needed to turn spike counts into per-neuron rates
				w.mu.Unlock()
			}
			if !strings.HasPrefix(line, "# stim ->") {
				fmt.Fprintln(os.Stderr, line)
			}
		}
	}()
	stdin, err := cmd.StdinPipe()
	if err != nil {
		log.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		log.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		log.Fatalf("starting %s: %v", bp, err)
	}
	w.brain = stdin
	w.memFile = *memory
	start := time.Now()
	go w.readBrain(stdout, float64(*window)/1000)

	// web editor. index.html is embedded in the binary, but a copy on disk wins:
	// editing the page and reloading the browser then works without a rebuild.
	page := ""
	for _, c := range diskPages() {
		if _, err := os.Stat(c); err == nil {
			page = c
			break
		}
	}
	if page != "" {
		log.Printf("serving %s from disk", page)
	}
	http.HandleFunc("/", func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" && r.URL.Path != "/index.html" {
			http.NotFound(rw, r)
			return
		}
		if page != "" {
			rw.Header().Set("Cache-Control", "no-store") // edit, reload, see it
			http.ServeFile(rw, r, page)
			return
		}
		rw.Header().Set("Content-Type", "text/html; charset=utf-8")
		b, _ := static.ReadFile("index.html")
		rw.Write(b)
	})
	http.HandleFunc("/events", w.events)
	http.HandleFunc("/scene", func(rw http.ResponseWriter, r *http.Request) {
		w.mu.Lock()
		defer w.mu.Unlock()
		if r.Method == http.MethodPut { // objects + arena from the editor
			var sc Scene
			if err := json.NewDecoder(r.Body).Decode(&sc); err != nil {
				http.Error(rw, err.Error(), 400)
				return
			}
			w.sc.W, w.sc.H, w.sc.Objects = sc.W, sc.H, sc.Objects
			w.sc.Walls, w.sc.Border, w.sc.Consume = sc.Walls, sc.Border, sc.Consume
			if sc.Thresh != nil {
				w.sc.Thresh = sc.Thresh
			}
			if sc.Body != nil {
				w.sc.Body = sc.Body
			}
			w.broadcast("scene", w.sc)
		}
		json.NewEncoder(rw).Encode(w.sc)
	})
	http.HandleFunc("/fly", func(rw http.ResponseWriter, r *http.Request) {
		w.mu.Lock()
		defer w.mu.Unlock()
		json.NewDecoder(r.Body).Decode(&w.fly)
		w.prevD = [2]float64{}
	})
	// force: pretend a motor group fired, to test the body without the brain
	http.HandleFunc("/force", func(rw http.ResponseWriter, r *http.Request) {
		var f struct {
			Group string  `json:"group"`
			Count int     `json:"count"`
			Ms    float64 `json:"ms"`
		}
		if err := json.NewDecoder(r.Body).Decode(&f); err != nil || f.Group == "" {
			http.Error(rw, "want {group,count,ms}", 400)
			return
		}
		if f.Ms <= 0 {
			f.Ms = 300
		}
		w.mu.Lock()
		w.force[f.Group] = &forced{left: f.Ms, count: f.Count}
		w.mu.Unlock()
	})
	// save: the world, and the fly's memories with it
	http.HandleFunc("/save", func(rw http.ResponseWriter, r *http.Request) {
		w.mu.Lock()
		sc := w.sc
		sc.Fly = w.fly
		if w.memFile != "" {
			fmt.Fprintf(w.brain, "save %s\n", w.memFile)
		}
		w.mu.Unlock()
		b, _ := json.MarshalIndent(sc, "", "  ")
		if err := os.WriteFile(*scenePath, b, 0o644); err != nil {
			http.Error(rw, err.Error(), 500)
			return
		}
		if w.memFile != "" {
			fmt.Fprintf(rw, "saved %s + %s", *scenePath, w.memFile)
			return
		}
		fmt.Fprintf(rw, "saved %s (no -memory, so nothing learned was kept)", *scenePath)
	})

	// brain: send a raw flybrain command. Replies go to flyworld's stderr,
	// not back here, so watch the terminal for the answer.
	http.HandleFunc("/brain", func(rw http.ResponseWriter, r *http.Request) {
		line, err := io.ReadAll(io.LimitReader(r.Body, 4096))
		cmd := strings.TrimSpace(string(line))
		if err != nil || cmd == "" {
			http.Error(rw, "want a command line in the body", 400)
			return
		}
		w.mu.Lock()
		fmt.Fprintln(w.brain, cmd)
		w.mu.Unlock()
		fmt.Fprintf(rw, "sent: %s", cmd)
	})
	// Ctrl-C: tell the brain to save what it has learned, and stay alive until it
	// has. Exiting straight away breaks the brain's stdout pipe, and whether the
	// brain finishes saving before SIGPIPE kills it is a coin toss.
	if w.memFile != "" {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
		go func() {
			<-sig
			w.mu.Lock()
			fmt.Fprintf(w.brain, "save %s\n", w.memFile)
			w.mu.Unlock()
			for i := 0; i < 40; i++ { // up to 2 s, usually far less
				time.Sleep(50 * time.Millisecond)
				if st, err := os.Stat(w.memFile); err == nil && st.ModTime().After(start) {
					break
				}
			}
			log.Printf("saved %s", w.memFile)
			os.Exit(0)
		}()
	}

	log.Printf("flyworld editor: http://%s", *addr)
	log.Fatal(http.ListenAndServe(*addr, nil))
}

type forced struct {
	left  float64 // ms remaining
	count int
}

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(s string) error { *m = append(*m, s); return nil }

// diskPages lists where a live index.html may sit, nearest first.
func diskPages() []string {
	out := []string{"index.html"}
	if exe, err := os.Executable(); err == nil {
		if exe, err = filepath.EvalSymlinks(exe); err == nil {
			out = append(out, filepath.Join(filepath.Dir(exe), "index.html"))
		}
	}
	return out
}

func findBrain() string {
	if exe, err := os.Executable(); err == nil {
		if exe, err = filepath.EvalSymlinks(exe); err == nil {
			d := filepath.Dir(exe)
			// next to flyworld, or in a sibling checkout: ../flybrain/flybrain
			for _, p := range []string{filepath.Join(d, "flybrain"), filepath.Join(d, "..", "flybrain", "flybrain")} {
				if st, err := os.Stat(p); err == nil && !st.IsDir() {
					return p
				}
			}
		}
	}
	return "flybrain" // from $PATH
}

func defaultScene() Scene {
	return Scene{W: 300, H: 200, Fly: Fly{X: 150, Y: 100},
		Objects: []Obj{
			{ID: 1, Type: "light", X: 260, Y: 160, R: 150, S: 1},
			{ID: 2, Type: "odor", X: 60, Y: 50, R: 40, S: 1, Channel: "ORN_DM1"},
			{ID: 3, Type: "bitter", X: 60, Y: 50, R: 15, S: 1},
			{ID: 4, Type: "sugar", X: 240, Y: 40, R: 15, S: 1},
		}}
}

// readBrain collects one window of motor counts, then advances the world.
func (w *World) readBrain(r io.Reader, dt float64) {
	sc := bufio.NewScanner(r)
	last := groups[len(groups)-1][0]
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) != 4 || f[0] != "W" {
			continue
		}
		n, _ := strconv.Atoi(f[3])
		w.mu.Lock()
		w.motor[f[2]] = n
		if f[2] == last {
			w.t, _ = strconv.ParseFloat(f[1], 64)
			w.tick(dt)
		}
		w.mu.Unlock()
	}
	log.Fatal("brain exited")
}

func (w *World) tick(dt float64) {
	m, fl := w.motor, &w.fly

	// forced groups (from the browser) stand in for real spikes
	for k, f := range w.force {
		f.left -= dt * 1000
		if f.left <= 0 {
			delete(w.force, k)
			continue
		}
		if m[k] < f.count {
			m[k] = f.count
		}
	}

	// --- body: motor counts -> movement ---
	// Escaping and backing up are both urgent and can fire at once; whichever
	// group is further past its own threshold wins, rather than a fixed priority.
	v := 1.0 // flies walk by default
	w.holdLeft -= dt * 1000
	flee := float64(m["flee"]) / float64(max(1, w.sc.Thresh["flee"]))
	back := float64(m["back"]) / float64(max(1, w.sc.Thresh["back"]))
	switch {
	case flee >= 1 || back >= 1:
		// flee_speed decides what an escape means for a walking body: positive
		// sprints away from whatever is behind, negative retreats from what is ahead.
		v = w.sc.Body["flee_speed"]
		if back > flee {
			v = -1
		}
		w.holdV, w.holdLeft = v, w.holdMs
	case w.holdLeft > 0:
		v = w.holdV
	case m["eat"] >= w.sc.Thresh["eat"]:
		v = 0 // stop to eat
	}
	w.omega = w.turnSign*w.turnGain*float64(m["turnL"]-m["turnR"]) + w.wander*rand.NormFloat64()
	w.omega = math.Max(-6, math.Min(6, w.omega))
	fl.H = math.Mod(fl.H+w.omega*dt, 2*math.Pi)
	nx := fl.X + math.Cos(fl.H)*v*w.speed*dt
	ny := fl.Y + math.Sin(fl.H)*v*w.speed*dt
	if !w.crosses(fl.X, fl.Y, nx, ny) { // an interior wall stops the body dead
		fl.X, fl.Y = nx, ny
	}
	if w.border() {
		fl.X, fl.Y = clamp(fl.X, 1, w.sc.W-1), clamp(fl.Y, 1, w.sc.H-1)
	} else {
		fl.X, fl.Y = wrap(fl.X, w.sc.W), wrap(fl.Y, w.sc.H)
	}

	// --- senses: world -> stimulation rates ---
	rate := map[string]float64{}
	side := [2]string{"left", "right"}
	sgn := [2]float64{1, -1} // left = +90deg (CCW)
	for s := 0; s < 2; s++ {
		// ocelli: lights, each eye looks 50deg off the midline
		axis := fl.H + sgn[s]*50*math.Pi/180
		// antennae: 2 mm ahead, 2 mm to the side (exaggerated, real flies ~0.3 mm)
		ax := fl.X + 2*math.Cos(fl.H) + 2*math.Cos(fl.H+sgn[s]*math.Pi/2)
		ay := fl.Y + 2*math.Sin(fl.H) + 2*math.Sin(fl.H+sgn[s]*math.Pi/2)
		for _, o := range w.sc.Objects {
			switch o.Type {
			case "light":
				o.R = math.Max(o.R, 1)
				ox, oy := w.dxy(fl.X, fl.Y, o.X, o.Y)
				d := math.Hypot(ox, oy)
				c := math.Cos(math.Atan2(oy, ox) - axis)
				if c > 0 {
					rate["ocellar&"+side[s]] += w.lightGain * o.S * c / (1 + sq(d/o.R))
				}
			case "odor":
				if o.Channel == "" {
					o.Channel = "ORN_DM1"
				}
				o.R = math.Max(o.R, 1)
				d := math.Hypot(w.dxy(ax, ay, o.X, o.Y))
				rate[o.Channel+"&"+side[s]] += 150 * o.S * math.Exp(-sq(d)/(2*sq(o.R)))
			}
		}
		// looming: how fast the wall ahead of each eye (30deg off midline) approaches
		D := w.lookAhead(fl.X, fl.Y, fl.H+sgn[s]*30*math.Pi/180)
		if p := w.prevD[s]; p > 0 && D < 60 {
			rate["LPLC2&"+side[s]] = w.loomGain * math.Max(0, (p-D)/dt) / D // ~ 1/time-to-contact
		}
		w.prevD[s] = D
		// touch: this antenna is against something solid
		touch := w.border() && (ax < 3 || ax > w.sc.W-3 || ay < 3 || ay > w.sc.H-3)
		for _, wl := range w.sc.Walls {
			if !touch && segDist(ax, ay, wl) < 3 {
				touch = true
			}
		}
		if touch {
			rate["head_bristle&"+side[s]] = 120
		}
	}
	rate["ocellar&center"] = (rate["ocellar&left"] + rate["ocellar&right"]) / 2
	// self-motion: turning left makes the world sweep front-to-back across the RIGHT eye,
	// which is what HS cells on that side respond to
	if w.omega > 0 {
		rate[`\bHS[ENS]\b&right`] = 40 * w.omega
	} else {
		rate[`\bHS[ENS]\b&left`] = -40 * w.omega
	}
	// taste underfoot (+ reward dopamine for sugar: the model lacks the gut's reward signal)
	for _, o := range w.sc.Objects {
		if math.Hypot(w.dxy(fl.X, fl.Y, o.X, o.Y)) > o.R {
			continue
		}
		switch o.Type {
		case "sugar":
			rate["sugar/water"] += 100 * o.S
			rate["PAM"] += 50 * o.S
		case "bitter":
			rate["bitter"] += 100 * o.S
		}
	}

	// eating a sugar patch uses it up
	if over := m["eat"] - w.sc.Thresh["eat"]; w.consume() && over > 0 {
		amt := float64(over) * w.sc.Body["eat_shrink"]
		keep, ate := w.sc.Objects[:0], false
		for _, o := range w.sc.Objects {
			if o.Type == "sugar" && math.Hypot(w.dxy(fl.X, fl.Y, o.X, o.Y)) <= o.R {
				o.R, ate = o.R-amt, true
				if o.R <= 0 {
					continue // finished it
				}
			}
			keep = append(keep, o)
		}
		w.sc.Objects = keep
		if ate {
			w.broadcast("scene", w.sc)
		}
	}

	// selectors no longer present fall back to 0, so their baselines decay too
	for k := range w.sense {
		if _, ok := rate[k]; !ok {
			rate[k] = 0
		}
	}

	// Sensory adaptation. Receptor neurons report change, not absolute level: a
	// step gives a full transient that decays to adaptTonic of itself as the
	// baseline catches up. Cheaper as well as more lifelike, since a fly sitting
	// in steady light stops driving its eye at all.
	//
	// Skipped for LPLC2 and HS, which are already change detectors (adapting them
	// would differentiate twice), for PAM, which is our reward injection rather
	// than a sense, and for taste: a fly standing in food does not stop tasting
	// it, and an aversive signal that fades away cannot condition anything.
	if w.adaptTau > 0 {
		for k, raw := range rate {
			if unadapted(k) {
				continue
			}
			base := w.base[k]
			rate[k] = math.Max(0, raw-(1-w.adaptTonic)*base)
			w.base[k] = base + (raw-base)*dt*1000/w.adaptTau
		}
	}
	for k, r := range rate {
		hz := int(math.Min(150, r) + 0.5)
		if hz != w.sense[k] {
			fmt.Fprintf(w.brain, "stim %s %d\n", k, hz)
			w.sense[k] = hz
		}
	}

	if w.logTick {
		var b strings.Builder
		fmt.Fprintf(&b, "%7.1f (%5.1f,%5.1f) v=%+.0f", w.t, fl.X, fl.Y, v)
		for _, g := range groups {
			fmt.Fprintf(&b, " %s=%d", g[0], m[g[0]])
		}
		keys := make([]string, 0, len(w.sense))
		for k, r := range w.sense {
			if r > 0 {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(&b, " %s=%d", k, w.sense[k])
		}
		fmt.Fprintln(os.Stderr, b.String())
	}
	w.broadcast("tick", map[string]any{"t": w.t, "fly": w.fly, "motor": w.motor,
		"sense": w.sense, "v": v, "size": w.gsize, "dt": dt})
}

// lookAhead: distance from (x,y) along heading h to the nearest solid thing —
// the arena edge if it is closed, and any interior wall.
func (w *World) lookAhead(x, y, h float64) float64 {
	dx, dy := math.Cos(h), math.Sin(h)
	d := math.Inf(1)
	if w.border() {
		if dx > 1e-9 {
			d = math.Min(d, (w.sc.W-x)/dx)
		} else if dx < -1e-9 {
			d = math.Min(d, -x/dx)
		}
		if dy > 1e-9 {
			d = math.Min(d, (w.sc.H-y)/dy)
		} else if dy < -1e-9 {
			d = math.Min(d, -y/dy)
		}
	}
	for _, wl := range w.sc.Walls {
		// ray (x,y)+t(dx,dy) against segment wl, t > 0
		ex, ey := wl.X2-wl.X1, wl.Y2-wl.Y1
		den := dx*ey - dy*ex
		if math.Abs(den) < 1e-12 {
			continue
		}
		rx, ry := wl.X1-x, wl.Y1-y
		t := (rx*ey - ry*ex) / den
		u := (rx*dy - ry*dx) / den
		if t > 0 && u >= 0 && u <= 1 {
			d = math.Min(d, t)
		}
	}
	return math.Max(d, 0.1)
}

// crosses reports whether the step a->b passes through an interior wall.
func (w *World) crosses(ax, ay, bx, by float64) bool {
	for _, wl := range w.sc.Walls {
		if segSeg(ax, ay, bx, by, wl.X1, wl.Y1, wl.X2, wl.Y2) {
			return true
		}
	}
	return false
}

func orient(ax, ay, bx, by, px, py float64) float64 {
	return (bx-ax)*(py-ay) - (by-ay)*(px-ax)
}

func segSeg(ax, ay, bx, by, cx, cy, dx, dy float64) bool {
	d1, d2 := orient(cx, cy, dx, dy, ax, ay), orient(cx, cy, dx, dy, bx, by)
	d3, d4 := orient(ax, ay, bx, by, cx, cy), orient(ax, ay, bx, by, dx, dy)
	return d1*d2 < 0 && d3*d4 < 0
}

// segDist: distance from a point to a wall segment.
func segDist(px, py float64, wl Wall) float64 {
	ex, ey := wl.X2-wl.X1, wl.Y2-wl.Y1
	l2 := ex*ex + ey*ey
	if l2 < 1e-12 {
		return math.Hypot(px-wl.X1, py-wl.Y1)
	}
	t := clamp(((px-wl.X1)*ex+(py-wl.Y1)*ey)/l2, 0, 1)
	return math.Hypot(px-(wl.X1+t*ex), py-(wl.Y1+t*ey))
}

func wrap(x, n float64) float64 {
	x = math.Mod(x, n)
	if x < 0 {
		x += n
	}
	return x
}

func (w *World) broadcast(event string, v any) {
	b, _ := json.Marshal(v)
	msg := []byte("event: " + event + "\ndata: " + string(b) + "\n\n")
	for c := range w.clients {
		select {
		case c <- msg:
		default: // slow client: drop frame
		}
	}
}

// events streams ticks and scene changes to a browser (server-sent events).
func (w *World) events(rw http.ResponseWriter, r *http.Request) {
	fl, ok := rw.(http.Flusher)
	if !ok {
		http.Error(rw, "no streaming", 500)
		return
	}
	rw.Header().Set("Content-Type", "text/event-stream")
	rw.Header().Set("Cache-Control", "no-cache")
	c := make(chan []byte, 64)
	w.mu.Lock()
	w.clients[c] = true
	w.broadcast("scene", w.sc)
	w.mu.Unlock()
	defer func() { w.mu.Lock(); delete(w.clients, c); w.mu.Unlock() }()
	for {
		select {
		case msg := <-c:
			rw.Write(msg)
			fl.Flush()
		case <-r.Context().Done():
			return
		}
	}
}

// unadapted: senses that report a steady level rather than a change.
func unadapted(sel string) bool {
	switch {
	case strings.Contains(sel, "LPLC2"), strings.Contains(sel, "HS["): // already change detectors
		return true
	case strings.HasPrefix(sel, "PAM"): // reward injection, not a sense
		return true
	case strings.Contains(sel, "sugar/water"), strings.Contains(sel, "bitter"): // contact chemosensation
		return true
	}
	return false
}

func sq(x float64) float64 { return x * x }

func clamp(x, lo, hi float64) float64 { return math.Max(lo, math.Min(hi, x)) }
