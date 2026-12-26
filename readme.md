# flyworld

A 2D arena for [flybrain](../flybrain), the simulated fruit fly brain, with a live browser editor. Go standard library + one plain HTML page, no dependencies.

## Requirements

- A built flybrain with its FlyWire data files (see the flybrain README). It needs the `&` selectors and `watch` command, i.e. the version from the same date as this repo.
- Go 1.21+ and a browser.

Suggested layout, two sibling checkouts:

    ~/src/flybrain/flybrain        (+ the .csv.gz data files)
    ~/src/flyworld/flyworld

## Running

`flyworld/` is a small world for the fly: a flat arena (like a lab dish) with lamps, odor sources, sugar and bitter patches. It runs flybrain as a child process, turns the fly's position into senses, and turns its descending neurons into walking. You watch and edit it live in a browser.

    go build && ./flyworld
    # open http://localhost:8080

flybrain is looked up next to the flyworld executable, then in a sibling checkout (`../flybrain/flybrain`), then on `$PATH`; or point at it with `-brain`. flybrain finds its connectome files next to itself as usual. The world runs on the brain's clock: every 50 ms brain window advances the world 50 ms, so a slow brain means a slow-motion world, never a desync.

### The editor

`index.html` is embedded in the binary, so **a copy on disk wins**: edit the page and reload the browser, no rebuild. flyworld logs `serving index.html from disk` at startup when it finds one. Without a copy next to the binary or in the working directory it serves the embedded version, which only changes when you rebuild.


- **Drag** objects to move them while the fly runs. **Shift-drag** duplicates.
- **Mouse wheel** over an object changes its radius; **shift-wheel** changes its strength.
- **Drag the fly** to place it; **wheel over the fly** rotates it.
- Keys: `1` lamp, `2` odor, `3` sugar, `4` bitter (added at the cursor), `D` duplicate selected, `Del` delete, `S` save scene, `C` clear trail, `E` export SVG.
- Click an object to edit its numbers in the side panel; for odors, `channel` is the ORN type it excites (default `ORN_DM1`).
- The side panel shows live **senses** (Hz sent to the brain) and **motor** counts.
- **Click a motor group's name** to fire it by hand for 300 ms — test the body without waiting for the brain to cooperate. The bar turns orange whenever a group is over its threshold, forced or real.
- **Edit thresholds and body settings** in their own sections below the motor bars. Changes take effect on the next tick and are saved with the scene, so the matching flags are only defaults for a scene that has none.
- **Export SVG** writes arena, patches and the fly's trail in real millimetres: ready for a pen plotter.

Scenes are JSON (`-scene`, default `scene.json`), plain enough to diff in git.

### What the world sends to the brain (every tick)

| World | Brain selector | Notes |
|---|---|---|
| Lamp brightness per eye | `ocellar&left`, `ocellar&right`, `ocellar&center` | Each eye looks 50° off the midline; light falls off with distance |
| Odor concentration at each antenna | `<channel>&left`, `<channel>&right` | Gaussian plume; antennae exaggerated to 4 mm apart so the difference is usable |
| Wall approaching each eye | `LPLC2&left`, `LPLC2&right` | ∝ 1 / time-to-contact, within 60 mm, scaled by `-loom-gain` |
| Antenna against a wall | `head_bristle&left`, `head_bristle&right` | Touch |
| The fly's own turning | `\bHS[ENS]\b&right` when turning left, `&left` when turning right | Self-motion seen as optic flow |
| Standing on sugar | `sugar/water` 100 Hz + `PAM` 50 Hz | The PAM part stands in for the gut's reward signal, which the model lacks |
| Standing on bitter | `bitter` 100 Hz | Drives punishment dopamine by itself |

### Sensory adaptation

Real receptor neurons report *change*, not absolute level: walk into a lit room and the ocelli fall quiet within a second. Without this, a fly sitting still in steady light drives its eye at full rate forever, which is both wrong and expensive.

Each sense keeps a baseline that chases the raw stimulus with time constant `-adapt-tau`. What reaches the brain is `raw − (1 − tonic) × baseline`, floored at zero. A step gives the full transient, decaying to `-adapt-tonic` of itself; a stimulus that goes away takes the output to zero and then recovers sensitivity as the baseline decays.

Measured with a motionless fly facing a steady lamp: `ocellar&left` 77 → 24 Hz over 800 ms, settling at 15 Hz (0.2 × 77). Turn the fly away and it goes to 0; turn back and the full transient returns.

`LPLC2` and `HS` are exempt — they are already change detectors, and adapting them would differentiate twice. `PAM` is exempt because it is our reward injection, not a sense.

**On speed:** cost tracks how many neurons are awake, and a neuron with any stimulation rate at all stays awake. So adapting to a tonic floor only buys what the quieter downstream saves (about 25% on a test brain), while adapting all the way to zero is free — a fly in an unchanging world stops costing anything. `-adapt-tonic 0` makes every sense a pure change detector and is the setting to try if you need the speed.

### What the brain does to the body

Walks forward by default at `-speed` mm/s. Stops to eat, backs up, or bolts when the matching group's spikes per window cross its threshold (`-eat-th`, `-back-th`, `-flee-th`) — a single stray spike should not change what the fly is doing. When escape and reverse fire at once, whichever is further past its own threshold wins; neither has fixed priority. Both are ballistic: once triggered they persist for `-hold` ms instead of being re-decided every window.

What an escape *means* for a walking body is a judgement call, so it is a setting: `flee_speed`, in the **body** section of the side panel, in units of walking speed. Positive (the default, +3) sprints forward — the giant fibre as an accelerator. Negative retreats from whatever is ahead. Either way `back` still reverses when it wins, so with a positive `flee_speed` the two do different things and can be told apart. Like thresholds it lives in the scene, and `-flee-speed` is only the default for a scene without one.

### Thresholds

A threshold is spikes per window for the whole group, so it depends on how many neurons are in it:

    spikes per window = firing rate (Hz) × neurons in group × window (0.05 s)

`DNp01` and `DNg15` are two neurons each, so `-flee-th 15` means roughly 150 Hz and `-back-th 25` roughly 250 Hz — a real commitment, not a flicker. **Re-tune after any `-group` change**, because a group of 300 neurons and a group of 2 produce completely different counts. Read the distribution off your own run:

    ./flyworld -log 2>&1 | grep -o 'back=[0-9]*' | sort -t= -k2 -n | uniq -c

Put the threshold above the resting chatter and below the peaks. Easier still: edit the box in the side panel while watching the fly, then press `S`.

A saved scene carries its thresholds, and they win over the flags. Delete the `thresholds` block from the JSON to go back to flag defaults.

**The default groups are guesses, and the connectome can overrule them.** `-group name=selector` re-points any of `turnL turnR back flee eat` at different neurons, or adds a group of your own, without recompiling:

    ./flyworld -group back=DNg15 -group probe='MBON&left'

Before trusting a default, ask the wiring what a stimulus actually reaches — flybrain's `downstream <regex>` and `upstream <regex>` answer that without running anything. Head touch, for instance, does not reach `MDN` in this connectome at all — which is why `back` defaults to `DNg15`, the strongest head-touch descending output there is (+1009 mV over 147 synapses, bilateral). The connectome says touch drives it; what behaviour it produces is not in the data, so treat "reverse" as a working guess.

Turning is `-turn-gain` × (left − right `DNa02`) rad/s, plus `-wander` random turning (real flies meander; without it a quiet brain walks in a straight line).

**Speed is in fly time, not wall-clock time.** The world advances 50 ms per brain window, and the real connectome runs well below real time, so a biologically correct 10 mm/s can look like the fly is standing still. Raise `-speed` until the motion reads on screen; it changes how far the fly travels per unit of brain time, nothing else.

### Calibrating the turn sign

Whether left DNa02 really means "turn left" in this model is still unverified, and flyworld can test it. Turning produces HS input, HS drives the steering neurons, steering changes turning: a loop. Run with `-wander 0.5` and watch the trail:

- smooth, gently curving paths → the loop corrects itself (correct sign)
- tight spirals or spinning in place → the loop amplifies itself: run with `-turn-sign -1`

### Flags

| Flag | Default | |
|---|---|---|
| `-addr` | `localhost:8080` | Editor address |
| `-scene` | `scene.json` | Scene file to load / save |
| `-brain` | next to flyworld, `../flybrain/flybrain`, `$PATH` | flybrain executable |
| `-memory` | | Passed to flybrain: learned memories persist across runs |
| `-window` | 50 | Tick length, ms |
| `-speed` | 10 | Walking speed, mm/s of *brain* time (see above) |
| `-turn-gain`, `-turn-sign` | 0.4, +1 | Steering strength and direction |
| `-wander` | 0.8 | Random turning, rad/s |
| `-loom-gain` | 300 | Hz per 1/s of inverse time-to-contact into LPLC2 |
| `-light-gain` | 120 | Hz at a lamp's centre into the ocelli |
| `-adapt-tau` | 400 | Sensory adaptation time constant, ms (0 = off) |
| `-adapt-tonic` | 0.2 | Fraction of a steady stimulus that survives adaptation (0 = pure change detector) |
| `-eat-th`, `-back-th`, `-flee-th` | 20, 25, 15 | Spikes per window needed to stop, reverse, bolt |
| `-flee-speed` | 3 | Body speed during an escape, in units of `-speed`; editable in the panel as `flee_speed` |
| `-hold` | 250 | How long an escape or reversal persists, ms |
| `-group name=sel` | | Override or add a motor readout group (repeatable) |
| `-log` | off | Print every tick to stderr: time, position, speed, motor counts, non-zero senses |
| `-brain-args` | | Extra flybrain flags, e.g. `"-lr 0.05"` |

flybrain always runs with `-live -q -learn` here, so the mushroom body learns from everything the fly experiences.

### First experiment: learning to avoid a smell

The default scene puts an `ORN_DM1` odor source on top of a bitter patch, with a sugar patch elsewhere. Watch the trail near the odor over a few minutes: if the fly learns, its visits to the odor should get shorter or rarer after it has stepped into bitter a few times. Then drag the odor away from the bitter patch: a fly that learned should still avoid the smell alone. Run with `-memory fly.mem` and the aversion survives a restart.

Whether DM1 attracts the fly at all in this model is part of the experiment: try other `channel`s if it ignores it.

## The interface to the brain

flyworld only speaks flybrain's text protocol, so swapping either side is easy:

- **world → brain** (stdin): `stim <selector> <hz>`, sent only when a rate changes
- **brain → world** (stdout): `W <t_ms> <group> <spikes>`, one line per watched group per window; the last group (`eat`) closes a window and triggers a world tick

flybrain is started as `flybrain -live -q -learn -window 50 -watch turnL=DNa02&left -watch turnR=DNa02&right -watch back=DNg15 -watch flee=DNp01 -watch eat=ingestion_motor|proboscis_motor`.