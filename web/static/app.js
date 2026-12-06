// Auto-dismiss flash messages
setTimeout(function() {
    var flash = document.getElementById('flash');
    if (!flash) return;
    flash.classList.add('is-fading');
    setTimeout(function() { flash.remove(); }, 400);
}, 5000);

// Add CSRF token to HTMX requests
document.body.addEventListener('htmx:configRequest', function(event) {
    var token = document.querySelector('meta[name="csrf-token"]').getAttribute('content');
    event.detail.headers['X-CSRF-Token'] = token;
});

// Live activity: /events emits one JSON object per VM or cluster change
// ({time, kind, name, state, source, detail, level}). Update any status chip
// for that object on the page and, on the dashboard, prepend it to the
// activity log, which the server renders with recent history on page load.
(function() {
    var statusEl = document.getElementById('event-status');
    if (!statusEl || !window.EventSource) return;
    var statusText = document.getElementById('event-status-text');
    var log = document.getElementById('event-log');
    var logChip = document.getElementById('log-chip');
    var chipStates = ['created', 'starting', 'running', 'stopping', 'stopped', 'error', 'creating', 'deleted'];

    function clock(date) {
        return date.toLocaleTimeString([], { hour12: false });
    }

    // Show server-rendered timestamps in the browser's timezone.
    if (log) {
        log.querySelectorAll('time[datetime]').forEach(function(t) {
            var d = new Date(t.getAttribute('datetime'));
            if (!isNaN(d)) t.textContent = clock(d);
        });
    }

    function setLive(live) {
        statusEl.classList.toggle('is-live', live);
        statusEl.classList.toggle('is-down', !live);
        statusText.textContent = live ? 'event stream live' : 'event stream reconnecting';
        if (logChip) logChip.className = live ? 'chip chip-running' : 'chip chip-error';
    }

    function updateChips(ev) {
        if (chipStates.indexOf(ev.state) === -1) return;
        var attr = 'data-' + ev.kind;
        document.querySelectorAll('[' + attr + ']').forEach(function(el) {
            if (el.getAttribute(attr) !== ev.name) return;
            var chip = el.querySelector('[data-state]');
            if (!chip) return;
            chip.className = 'chip chip-' + ev.state;
            var label = chip.querySelector('[data-state-label]');
            if (label) label.textContent = ev.state;
        });
    }

    function span(cls, text) {
        var el = document.createElement('span');
        el.className = cls;
        el.textContent = text;
        return el;
    }

    function appendLog(ev) {
        if (!log) return;
        var empty = log.querySelector('.log-empty');
        if (empty) empty.remove();

        var li = document.createElement('li');
        li.className = 'is-new';
        var ts = document.createElement('time');
        ts.className = 'ts';
        ts.setAttribute('datetime', ev.time);
        ts.textContent = clock(new Date(ev.time));
        var obj = span('obj', '');
        if (ev.kind === 'cluster') {
            obj.appendChild(span('kind', 'cluster'));
            obj.appendChild(document.createTextNode(' '));
        }
        obj.appendChild(span('tok-data', ev.name));
        obj.appendChild(document.createTextNode(' \u2192 ' + ev.state));
        li.appendChild(ts);
        li.appendChild(span('lvl-' + ev.level, '[' + String(ev.level).toUpperCase() + ']'));
        li.appendChild(obj);
        li.appendChild(span('src', ev.source));
        if (ev.detail) li.appendChild(span('detail', ev.detail));
        log.insertBefore(li, log.firstChild);
        while (log.children.length > 50) log.removeChild(log.lastChild);
    }

    var source = new EventSource('/events');
    source.addEventListener('open', function() { setLive(true); });
    source.addEventListener('error', function() { setLive(false); });
    source.addEventListener('activity', function(e) {
        var ev;
        try { ev = JSON.parse(e.data); } catch (err) { return; }
        if (!ev || !ev.kind || !ev.name || !ev.state) return;
        updateChips(ev);
        appendLog(ev);
    });
    // Resource samples (every 5s) are handled by the resources module below.
    source.addEventListener('stats', function(e) {
        var snap;
        try { snap = JSON.parse(e.data); } catch (err) { return; }
        document.dispatchEvent(new CustomEvent('vmm:stats', { detail: snap }));
    });
})();

// Resource use. vmm-web samples every running VM's hypervisor process every
// 5s and sends each round as a `stats` event ({time, host, vms: {name:
// usage}}). This fills the VM list's meters, the dashboard's host load and,
// on a running VM's page, its 15-minute charts and the guest's own memory
// view (polled over SSH while the page is open).
(function() {
    var rows = document.querySelectorAll('[data-usage]');
    var hostPanel = document.getElementById('host-usage');
    var resources = document.getElementById('resources');
    if (!rows.length && !hostPanel && !resources) return;

    var WINDOW_MS = 15 * 60 * 1000;
    var INTERVAL_MS = 5000;
    var SVGNS = 'http://www.w3.org/2000/svg';

    function fmtBytes(b) {
        var mb = b / 1048576;
        if (mb < 1024) return Math.round(mb) + ' MB';
        return (mb / 1024).toFixed(mb < 10240 ? 1 : 0) + ' GB';
    }
    function fmtPct(p) { return (p < 10 ? p.toFixed(1) : Math.round(p)) + '%'; }
    function clock(t) { return new Date(t).toLocaleTimeString([], { hour12: false }); }
    function severity(el, pct) {
        el.classList.toggle('is-warn', pct >= 75 && pct < 90);
        el.classList.toggle('is-crit', pct >= 90);
    }
    function setText(root, sel, text) {
        var el = root.querySelector(sel);
        if (el) el.textContent = text;
    }

    // VM list: cpu and mem meters per running VM.
    function applyRows(snap) {
        document.querySelectorAll('[data-usage]').forEach(function(cell) {
            var row = cell.closest('[data-vm]');
            var u = row && snap.vms[row.getAttribute('data-vm')];
            var cpuBar = cell.querySelector('[data-meter="cpu"]');
            var memBar = cell.querySelector('[data-meter="mem"]');
            cell.classList.toggle('is-idle', !u);
            if (!u) {
                cpuBar.style.width = memBar.style.width = '0';
                setText(cell, '[data-val="cpu"]', '\u2014');
                setText(cell, '[data-val="mem"]', '\u2014');
                cell.removeAttribute('title');
                return;
            }
            cpuBar.style.width = u.cpu_percent + '%';
            severity(cpuBar, u.cpu_percent);
            // Host RSS climbs towards 100% in any VM that has been busy, so
            // memory isn't coloured by severity.
            memBar.style.width = u.mem_percent + '%';
            setText(cell, '[data-val="cpu"]', fmtPct(u.cpu_percent));
            setText(cell, '[data-val="mem"]', fmtPct(u.mem_percent));
            cell.title = 'CPU: ' + u.vcpus_busy.toFixed(2) + ' of ' + u.vcpus + ' vCPUs busy\n' +
                'Memory: ' + fmtBytes(u.rss_bytes) + ' of ' + u.memory_mb + ' MB backed by host RAM';
        });
    }

    // Dashboard: host-wide totals against capacity.
    function applyHost(snap) {
        if (!hostPanel) return;
        var h = snap.host;
        var memTotal = h.mem_total_bytes || 0;
        function meter(name, pct) {
            var el = hostPanel.querySelector('[data-host-meter="' + name + '"]');
            if (!el) return;
            el.style.width = Math.min(100, pct) + '%';
            severity(el, pct);
        }
        setText(hostPanel, '[data-host-val="busy"]', h.vcpus_busy.toFixed(1));
        setText(hostPanel, '[data-host-val="cores"]', 'of ' + h.cores + ' cores');
        meter('busy', h.cores ? h.vcpus_busy / h.cores * 100 : 0);
        setText(hostPanel, '[data-host-val="rss"]', fmtBytes(h.vms_rss_bytes));
        setText(hostPanel, '[data-host-val="memtotal"]', 'of ' + fmtBytes(memTotal));
        meter('rss', memTotal ? h.vms_rss_bytes / memTotal * 100 : 0);
        setText(hostPanel, '[data-host-val="committed"]', fmtBytes(h.committed_mb * 1048576));
        setText(hostPanel, '[data-host-val="memtotal2"]', 'of ' + fmtBytes(memTotal));
        meter('committed', memTotal ? h.committed_mb * 1048576 / memTotal * 100 : 0);
        setText(hostPanel, '[data-host-val="available"]',
            'running VMs\u2019 configured memory \u00b7 ' + fmtBytes(h.mem_available_bytes) + ' free on host');
        setText(hostPanel, '[data-host-val="running"]',
            h.running_vms + ' running VM' + (h.running_vms === 1 ? '' : 's') + ', sampled every 5s');
    }

    // A single-series line chart of the last 15 minutes. points: [{t, v}].
    function Spark(el, max, fmt, label) {
        this.el = el;
        this.max = max;
        this.fmt = fmt;
        this.label = label;
        this.points = [];
        this.index = -1;
        el.innerHTML = '';
        this.svg = document.createElementNS(SVGNS, 'svg');
        this.svg.setAttribute('viewBox', '0 0 300 100');
        this.svg.setAttribute('preserveAspectRatio', 'none');
        this.svg.setAttribute('aria-hidden', 'true');
        [[0, 'grid-line'], [50, 'grid-line'], [100, 'grid-line is-base']].forEach(function(g) {
            var line = document.createElementNS(SVGNS, 'line');
            line.setAttribute('x1', 0); line.setAttribute('x2', 300);
            line.setAttribute('y1', g[0]); line.setAttribute('y2', g[0]);
            line.setAttribute('class', g[1]);
            this.svg.appendChild(line);
        }, this);
        this.area = document.createElementNS(SVGNS, 'path');
        this.area.setAttribute('class', 'area');
        this.line = document.createElementNS(SVGNS, 'path');
        this.line.setAttribute('class', 'line');
        this.svg.appendChild(this.area);
        this.svg.appendChild(this.line);
        el.appendChild(this.svg);
        this.empty = document.createElement('div');
        this.empty.className = 'spark-empty';
        this.empty.textContent = 'collecting samples\u2026';
        el.appendChild(this.empty);
        this.cross = document.createElement('div');
        this.cross.className = 'spark-cross';
        this.dot = document.createElement('div');
        this.dot.className = 'spark-dot';
        this.tip = document.createElement('div');
        this.tip.className = 'spark-tip';
        el.appendChild(this.cross);
        el.appendChild(this.dot);
        el.appendChild(this.tip);

        var self = this;
        el.addEventListener('mousemove', function(e) {
            var rect = el.getBoundingClientRect();
            self.hoverAt((e.clientX - rect.left) / rect.width);
        });
        el.addEventListener('mouseleave', function() { self.hide(); });
        el.addEventListener('focus', function() { self.show(self.points.length - 1); });
        el.addEventListener('blur', function() { self.hide(); });
        el.addEventListener('keydown', function(e) {
            if (e.key === 'ArrowLeft') { self.show(Math.max(0, self.index - 1)); e.preventDefault(); }
            if (e.key === 'ArrowRight') { self.show(Math.min(self.points.length - 1, self.index + 1)); e.preventDefault(); }
        });
    }
    Spark.prototype.x = function(t) { return (t - (this.now - WINDOW_MS)) / WINDOW_MS * 300; };
    Spark.prototype.y = function(v) { return 100 - Math.min(1, Math.max(0, v / this.max)) * 100; };
    Spark.prototype.add = function(t, v) {
        this.points.push({ t: t, v: v });
        this.render();
    };
    Spark.prototype.render = function() {
        this.now = Date.now();
        var cutoff = this.now - WINDOW_MS;
        while (this.points.length && this.points[0].t < cutoff) this.points.shift();
        this.empty.style.display = this.points.length > 1 ? 'none' : '';
        // Break the line where samples are missing (vmm-web restarted, a
        // VM paused for a snapshot) rather than draw a misleading slope.
        var line = '', area = '', start = null, prev = null, self = this;
        function close() {
            if (start !== null) area += 'L' + self.x(prev.t).toFixed(1) + ',100L' + self.x(start.t).toFixed(1) + ',100Z';
        }
        this.points.forEach(function(p) {
            var xy = self.x(p.t).toFixed(1) + ',' + self.y(p.v).toFixed(1);
            if (!prev || p.t - prev.t > INTERVAL_MS * 2.5) {
                close();
                line += 'M' + xy;
                area += 'M' + xy;
                start = p;
            } else {
                line += 'L' + xy;
                area += 'L' + xy;
            }
            prev = p;
        });
        close();
        this.line.setAttribute('d', line);
        this.area.setAttribute('d', area);
        if (this.points.length) {
            var last = this.points[this.points.length - 1];
            var peak = Math.max.apply(null, this.points.map(function(p) { return p.v; }));
            this.el.setAttribute('aria-label', this.label + ': ' + this.fmt(last.v) + ' now, peak ' + this.fmt(peak) + ' in the last 15 minutes');
        }
        if (this.el.classList.contains('is-hover') && this.index >= 0) this.show(Math.min(this.index, this.points.length - 1));
    };
    Spark.prototype.hoverAt = function(frac) {
        if (!this.points.length) return;
        var t = this.now - WINDOW_MS + frac * WINDOW_MS;
        var best = 0;
        for (var i = 1; i < this.points.length; i++) {
            if (Math.abs(this.points[i].t - t) < Math.abs(this.points[best].t - t)) best = i;
        }
        this.show(best);
    };
    Spark.prototype.show = function(i) {
        if (i < 0 || i >= this.points.length) return;
        this.index = i;
        var p = this.points[i];
        var left = this.x(p.t) / 300 * 100;
        var top = this.y(p.v);
        this.cross.style.left = left + '%';
        this.dot.style.left = left + '%';
        this.dot.style.top = top + '%';
        // Keep the tooltip inside the chart at either end.
        this.tip.style.left = Math.min(85, Math.max(15, left)) + '%';
        this.tip.textContent = clock(p.t) + ' \u00b7 ' + this.fmt(p.v);
        this.el.classList.add('is-hover');
    };
    Spark.prototype.hide = function() { this.el.classList.remove('is-hover'); };

    // VM page: charts, current values, and the guest view.
    var cpuSpark, memSpark, vmName, memoryMB;
    if (resources) {
        vmName = resources.getAttribute('data-resources');
        memoryMB = parseInt(resources.getAttribute('data-memory-mb'), 10) || 1;
        cpuSpark = new Spark(resources.querySelector('[data-spark="cpu"]'), 100, fmtPct, 'CPU use');
        memSpark = new Spark(resources.querySelector('[data-spark="mem"]'), memoryMB,
            function(v) { return Math.round(v) + ' MB'; }, 'Host memory');
        fetch('/api/v1/vms/' + encodeURIComponent(vmName) + '/stats', { credentials: 'same-origin' })
            .then(function(r) { return r.ok ? r.json() : null; })
            .then(function(data) {
                if (!data) return;
                data.history.forEach(function(u) { addUsage(u, false); });
                cpuSpark.render();
                memSpark.render();
                if (data.history.length) applyCurrent(data.history[data.history.length - 1]);
            });
        pollGuest();
    }

    function addUsage(u, draw) {
        var t = new Date(u.time).getTime();
        var last = cpuSpark.points[cpuSpark.points.length - 1];
        if (last && t <= last.t) return; // already have it (history raced the stream)
        cpuSpark.points.push({ t: t, v: u.cpu_percent });
        memSpark.points.push({ t: t, v: u.rss_bytes / 1048576 });
        if (draw) { cpuSpark.render(); memSpark.render(); }
    }

    function applyCurrent(u) {
        setText(resources, '[data-res="cpu"]', fmtPct(u.cpu_percent));
        setText(resources, '[data-res-note="cpu"]', u.vcpus_busy.toFixed(2) + ' of ' + u.vcpus + ' vCPU' + (u.vcpus === 1 ? '' : 's') + ' busy');
        setText(resources, '[data-res="mem"]', fmtBytes(u.rss_bytes));
    }

    function applyDetail(snap) {
        if (!resources) return;
        var u = snap.vms[vmName];
        if (!u) return;
        addUsage(u, true);
        applyCurrent(u);
    }

    function applyGuest(g) {
        var box = resources.querySelector('[data-guest]');
        var total = g.mem_total_bytes;
        setText(box, '[data-guest-val="used"]', fmtBytes(g.mem_used_bytes));
        setText(box, '[data-guest-val="note"]', 'used of ' + fmtBytes(total) + ' seen by the guest');
        ['used', 'cache', 'free'].forEach(function(k) {
            var bytes = g['mem_' + k + '_bytes'];
            var seg = box.querySelector('[data-seg="' + k + '"]');
            if (k !== 'free') seg.style.width = (total ? bytes / total * 100 : 0) + '%';
            setText(box, '[data-guest-val="' + k + '-v"]', fmtBytes(bytes));
        });
        setText(box, '[data-guest-val="load"]', [g.load1, g.load5, g.load15].map(function(l) { return l.toFixed(2); }).join('  '));
        setText(box, '[data-guest-val="disk"]', g.disk_total_bytes ?
            fmtBytes(g.disk_used_bytes) + ' of ' + fmtBytes(g.disk_total_bytes) + ' (' + Math.round(g.disk_used_bytes / g.disk_total_bytes * 100) + '%)' : '\u2014');
    }

    // Poll the guest every 10s while the page is visible; vmm-web closes
    // the SSH connection once nobody has asked for a minute.
    function pollGuest() {
        if (document.hidden) { setTimeout(pollGuest, 10000); return; }
        fetch('/api/v1/vms/' + encodeURIComponent(vmName) + '/guest-stats', { credentials: 'same-origin' })
            .then(function(r) { return r.json().then(function(body) { return { ok: r.ok, body: body }; }); })
            .then(function(res) {
                if (res.ok) applyGuest(res.body);
                else setText(resources, '[data-guest-val="note"]', 'guest view unavailable: ' + (res.body.error || 'error'));
            })
            .catch(function() { setText(resources, '[data-guest-val="note"]', 'guest view unavailable'); })
            .then(function() { setTimeout(pollGuest, 10000); });
    }

    function apply(snap) {
        if (!snap || !snap.vms) return;
        applyRows(snap);
        applyHost(snap);
        applyDetail(snap);
    }

    document.addEventListener('vmm:stats', function(e) { apply(e.detail); });
    if (rows.length || hostPanel) {
        fetch('/api/v1/stats', { credentials: 'same-origin' })
            .then(function(r) { return r.ok ? r.json() : null; })
            .then(function(snap) {
                if (!snap) return;
                applyRows(snap);
                applyHost(snap);
            });
    }
    // Rows swapped in by HTMX (start/stop buttons) start blank; fill them
    // from the latest round straight away.
    document.body.addEventListener('htmx:afterSwap', function() {
        fetch('/api/v1/stats', { credentials: 'same-origin' })
            .then(function(r) { return r.ok ? r.json() : null; })
            .then(function(snap) { if (snap) applyRows(snap); });
    });
})();

// Port forward management on VM create form
(function() {
    var addBtn = document.getElementById('add-port-forward');
    var container = document.getElementById('port-forwards');
    if (!addBtn || !container) return;

    addBtn.addEventListener('click', function() {
        var row = document.createElement('div');
        row.className = 'pf-row';
        row.innerHTML = '<input type="number" name="host_port" min="1" max="65535" placeholder="host port" class="input">' +
            '<span class="pf-sep">→</span>' +
            '<input type="number" name="guest_port" min="1" max="65535" placeholder="guest port" class="input">' +
            '<select name="protocol" class="input"><option value="tcp">tcp</option><option value="udp">udp</option></select>' +
            '<button type="button" class="pf-remove" title="Remove">✕</button>';
        container.appendChild(row);
    });

    container.addEventListener('click', function(e) {
        if (e.target.classList.contains('pf-remove')) {
            e.target.closest('.pf-row').remove();
        }
    });
})();

// Confirm dialogs for data-confirm buttons
document.addEventListener('submit', function(e) {
    var btn = e.submitter || e.target.querySelector('[data-confirm]');
    if (btn && btn.getAttribute('data-confirm')) {
        if (!confirm(btn.getAttribute('data-confirm'))) {
            e.preventDefault();
        }
    }
});

// Show a busy state on long-running action buttons (VM start/stop, snapshot
// create/restore).
// Runs after the confirm handler; skips if that handler cancelled submission.
document.addEventListener('submit', function(e) {
    if (e.defaultPrevented) return;
    var btn = e.submitter;
    if (btn && btn.getAttribute('data-busy')) {
        btn.disabled = true;
        btn.textContent = btn.getAttribute('data-busy');
        btn.classList.add('is-busy');
    }
});

// Show a busy state on download buttons
document.addEventListener('submit', function(e) {
    if (!e.target.classList.contains('download-form')) return;
    var btn = e.target.querySelector('.download-btn');
    if (btn) {
        btn.disabled = true;
        btn.innerHTML = '<span class="spinner"></span> Downloading';
        btn.classList.add('is-busy');
    }
});

// Cluster create: toggle fields based on cluster type (kubeadm vs openshift)
(function() {
    var typeSel = document.getElementById('cluster_type');
    if (!typeSel) return;
    var kubeadmEls = document.querySelectorAll('.kubeadm-only');
    var openshiftEls = document.querySelectorAll('.openshift-only');
    var imageSel = document.getElementById('image');
    var kernelSel = document.getElementById('kernel');
    var cpus = document.getElementById('cpus');
    var memory = document.getElementById('memory');
    var disk = document.getElementById('disk');

    function selectKernel(name) {
        if (!kernelSel) return;
        for (var i = 0; i < kernelSel.options.length; i++) {
            if (kernelSel.options[i].value === name) { kernelSel.value = name; return; }
        }
    }

    function apply() {
        var isOcp = typeSel.value === 'openshift';
        kubeadmEls.forEach(function(el) { el.classList.toggle('hidden', isOcp); });
        openshiftEls.forEach(function(el) { el.classList.toggle('hidden', !isOcp); });
        // A disabled control is not submitted, so the hidden image select won't
        // be sent (and won't trip its required attribute) for OpenShift.
        if (imageSel) { imageSel.disabled = isOcp; imageSel.required = !isOcp; }
        // Pick sensible defaults for the selected type.
        selectKernel(isOcp ? 'security-kernel' : 'k8s-kernel');
        if (cpus) cpus.value = isOcp ? 4 : 2;
        if (memory) memory.value = isOcp ? 8192 : 4096;
        if (disk) disk.value = isOcp ? 20480 : 10240;
    }

    typeSel.addEventListener('change', apply);
    apply();
})();

// Copy API key to clipboard
(function() {
    var btn = document.getElementById('copy-btn');
    if (!btn) return;
    btn.addEventListener('click', function() {
        var key = document.getElementById('api-key').textContent;
        navigator.clipboard.writeText(key).then(function() {
            btn.textContent = 'Copied';
            btn.classList.add('is-done');
            setTimeout(function() {
                btn.textContent = 'Copy';
                btn.classList.remove('is-done');
            }, 2000);
        });
    });
})();

// VM file browser: upload files (button or drag-and-drop) into the directory
// the browser is showing. The listing itself is an HTMX fragment in #vm-files
// that carries the current directory and upload URL as data attributes.
(function() {
    var panel = document.getElementById('files-panel');
    if (!panel) return;
    var input = document.getElementById('files-input');
    var queue = document.getElementById('upload-queue');
    var listing = document.getElementById('vm-files');
    var token = document.querySelector('meta[name="csrf-token"]').getAttribute('content');

    function current() { return listing.querySelector('[data-files-dir]'); }

    function addRow(name) {
        queue.classList.remove('hidden');
        var li = document.createElement('li');
        var label = document.createElement('span');
        label.className = 'name';
        label.textContent = name;
        var bar = document.createElement('span');
        bar.className = 'upload-bar';
        var fill = document.createElement('span');
        bar.appendChild(fill);
        var status = document.createElement('span');
        status.className = 'status';
        status.textContent = 'queued';
        li.appendChild(label);
        li.appendChild(bar);
        li.appendChild(status);
        queue.insertBefore(li, queue.firstChild);
        while (queue.children.length > 20) queue.removeChild(queue.lastChild);
        return {
            progress: function(pct) { fill.style.width = pct + '%'; status.textContent = pct + '%'; },
            done: function(msg) { li.classList.add('is-ok'); fill.style.width = '100%'; status.textContent = msg; },
            fail: function(msg) { li.classList.add('is-error'); fill.style.width = '100%'; status.textContent = msg; }
        };
    }

    function humanBytes(n) {
        var units = ['B', 'KB', 'MB', 'GB', 'TB'];
        var i = 0;
        while (n >= 1024 && i < units.length - 1) { n /= 1024; i++; }
        return (i === 0 ? n : n.toFixed(1)) + ' ' + units[i];
    }

    function uploadOne(file, dest) {
        var row = addRow(file.name);
        var max = parseInt(dest.getAttribute('data-max-upload'), 10);
        if (max && file.size > max) {
            row.fail('larger than ' + humanBytes(max));
            return Promise.resolve();
        }
        return new Promise(function(resolve) {
            var xhr = new XMLHttpRequest();
            xhr.open('POST', dest.getAttribute('data-upload-url') + '&name=' + encodeURIComponent(file.name));
            xhr.setRequestHeader('X-CSRF-Token', token);
            xhr.setRequestHeader('Content-Type', 'application/octet-stream');
            xhr.upload.addEventListener('progress', function(e) {
                if (e.lengthComputable) row.progress(Math.floor(e.loaded / e.total * 100));
            });
            xhr.addEventListener('load', function() {
                if (xhr.status === 201) {
                    row.done('uploaded ' + humanBytes(file.size));
                } else if (xhr.responseURL && xhr.responseURL.indexOf('/login') !== -1) {
                    row.fail('session expired, reload the page');
                } else {
                    row.fail(xhr.responseText.trim() || 'failed (' + xhr.status + ')');
                }
                resolve();
            });
            xhr.addEventListener('error', function() { row.fail('network error'); resolve(); });
            row.progress(0);
            xhr.send(file);
        });
    }

    // Upload one at a time, then refresh the listing so new files show up.
    function uploadAll(files) {
        var dest = current();
        if (!dest || !dest.getAttribute('data-upload-url')) {
            addRow(files.length ? files[0].name : 'upload').fail('open a directory first');
            return;
        }
        var chain = Promise.resolve();
        files.forEach(function(file) {
            chain = chain.then(function() { return uploadOne(file, dest); });
        });
        chain.then(function() {
            var dir = dest.getAttribute('data-files-dir');
            if (current() === dest) {
                htmx.ajax('GET', location.pathname + '/files?path=' + encodeURIComponent(dir), { target: '#vm-files' });
            }
        });
    }

    input.addEventListener('change', function() {
        uploadAll(Array.prototype.slice.call(input.files));
        input.value = '';
    });

    function hasFiles(e) {
        return e.dataTransfer && Array.prototype.indexOf.call(e.dataTransfer.types, 'Files') !== -1;
    }
    var depth = 0;
    panel.addEventListener('dragenter', function(e) {
        if (!hasFiles(e)) return;
        e.preventDefault();
        depth++;
        panel.classList.add('is-drop');
    });
    panel.addEventListener('dragover', function(e) {
        if (hasFiles(e)) e.preventDefault();
    });
    panel.addEventListener('dragleave', function() {
        if (--depth <= 0) { depth = 0; panel.classList.remove('is-drop'); }
    });
    panel.addEventListener('drop', function(e) {
        if (!hasFiles(e)) return;
        e.preventDefault();
        depth = 0;
        panel.classList.remove('is-drop');
        var files = [];
        var items = e.dataTransfer.items || [];
        for (var i = 0; i < e.dataTransfer.files.length; i++) {
            var entry = items[i] && items[i].webkitGetAsEntry ? items[i].webkitGetAsEntry() : null;
            if (entry && entry.isDirectory) {
                addRow(e.dataTransfer.files[i].name + '/').fail('folders are not supported, upload files');
                continue;
            }
            files.push(e.dataTransfer.files[i]);
        }
        if (files.length) uploadAll(files);
    });
})();
