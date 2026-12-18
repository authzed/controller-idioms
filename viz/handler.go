package viz

import (
	"encoding/json"
	"net/http"
)

// Handler returns a read-only http.Handler serving this Recorder's observed
// statecharts:
//
//	GET /                              HTML index and live view (client-side)
//	GET /pipelines                     JSON list of observed pipeline names
//	GET /pipelines/{name}/xstate.json  XState v5 config (see XState)
//	GET /pipelines/{name}/mermaid      text/plain Mermaid source (see Mermaid)
//	GET /pipelines/{name}/instances.json
//
// All paths are relative to the mount point, so Handler works whether
// mounted at "/" or behind an http.StripPrefix. An unknown pipeline name
// returns 404 on every /pipelines/{name}/... route.
//
// The HTML index loads the mermaid renderer from an unpinned CDN import at
// view time, so mount Handler only on trusted debug surfaces (e.g. behind
// auth, or a loopback-only debug listener); if the import fails — offline,
// air-gapped, CDN blocked — the view falls back to the raw mermaid source
// in a <pre>.
func (r *Recorder) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", r.handleIndex)
	mux.HandleFunc("GET /pipelines", r.handlePipelines)
	mux.HandleFunc("GET /pipelines/{name}/xstate.json", r.handleXState)
	mux.HandleFunc("GET /pipelines/{name}/mermaid", r.handleMermaid)
	mux.HandleFunc("GET /pipelines/{name}/instances.json", r.handleInstances)
	return mux
}

func (r *Recorder) handleIndex(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(indexHTML))
}

func (r *Recorder) handlePipelines(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, r.Pipelines())
}

func (r *Recorder) handleXState(w http.ResponseWriter, req *http.Request) {
	data, err := r.XState(req.PathValue("name"))
	if err != nil {
		http.NotFound(w, req)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	// XState only returns data for registered pipeline names, and the body is
	// served as JSON, never HTML.
	_, _ = w.Write(data) //nolint:gosec // G705: not reflected into an HTML context
}

func (r *Recorder) handleMermaid(w http.ResponseWriter, req *http.Request) {
	out, err := r.Mermaid(req.PathValue("name"))
	if err != nil {
		http.NotFound(w, req)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte(out))
}

func (r *Recorder) handleInstances(w http.ResponseWriter, req *http.Request) {
	name := req.PathValue("name")
	if _, ok := r.pipelineIfExists(name); !ok {
		http.NotFound(w, req)
		return
	}
	writeJSON(w, r.Instances(name))
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(v)
}

// indexHTML is a static single-page view: it lists pipelines and renders
// the selected one's live diagram and instance table entirely client-side,
// polling the JSON/mermaid routes above. Mermaid rendering loads from a
// CDN; when that import fails (offline, air-gapped cluster), the raw
// mermaid source is shown in a <pre> instead of a rendered diagram.
const indexHTML = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<title>viz</title>
<style>
 body { font-family: system-ui, sans-serif; margin: 2rem; }
 #pipelines button { margin: 0 .5rem .5rem 0; }
 #diagram { border: 1px solid #ccc; padding: 1rem; min-height: 200px; }
 table { border-collapse: collapse; margin-top: 1rem; }
 td, th { border: 1px solid #ccc; padding: .25rem .5rem; text-align: left; }
 pre { white-space: pre-wrap; }
</style>
</head>
<body>
<h1>viz</h1>
<p>Observed statecharts recorded from executed pipelines. Diagrams show only
branches actually taken, and grow as the controller runs.</p>
<div id="pipelines"></div>
<h2 id="current"></h2>
<div id="diagram"><pre id="mermaid-source"></pre></div>
<table id="instances">
<thead><tr><th>instance</th><th>state</th><th>outcome</th><th>detail</th><th>updated</th></tr></thead>
<tbody></tbody>
</table>
<script type="module">
let mermaid = null;
try {
  const mod = await import('https://cdn.jsdelivr.net/npm/mermaid@11/dist/mermaid.esm.min.mjs');
  mermaid = mod.default;
  mermaid.initialize({ startOnLoad: false });
} catch (e) {
  mermaid = null;
}

let current = null;

function escapeHTML(s) {
  return s.replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;').replace(/"/g, '&quot;');
}

async function loadPipelines() {
  const res = await fetch('pipelines');
  const names = (await res.json()) || [];
  const el = document.getElementById('pipelines');
  el.innerHTML = '';
  for (const name of names) {
    const btn = document.createElement('button');
    btn.textContent = name;
    btn.onclick = () => selectPipeline(name);
    el.appendChild(btn);
  }
  if (!current && names.length > 0) {
    await selectPipeline(names[0]);
  }
}

async function selectPipeline(name) {
  current = name;
  document.getElementById('current').textContent = name;
  await refresh();
}

async function refresh() {
  if (!current) return;

  const mermaidRes = await fetch('pipelines/' + encodeURIComponent(current) + '/mermaid');
  const source = await mermaidRes.text();
  const diagram = document.getElementById('diagram');
  let rendered = false;
  if (mermaid) {
    try {
      const { svg } = await mermaid.render('mermaid-svg-' + Date.now(), source);
      diagram.innerHTML = svg;
      rendered = true;
    } catch (e) {
      rendered = false;
    }
  }
  if (!rendered) {
    diagram.innerHTML = '<pre>' + escapeHTML(source) + '</pre>';
  }

  const instRes = await fetch('pipelines/' + encodeURIComponent(current) + '/instances.json');
  const instances = (await instRes.json()) || [];
  const tbody = document.querySelector('#instances tbody');
  tbody.innerHTML = '';
  for (const inst of instances) {
    const tr = document.createElement('tr');
    tr.innerHTML = '<td>' + escapeHTML(inst.ID) + '</td>' +
      '<td>' + escapeHTML(inst.CurrentState) + '</td>' +
      '<td>' + escapeHTML(inst.Outcome) + '</td>' +
      '<td>' + escapeHTML(inst.Detail || '') + '</td>' +
      '<td>' + escapeHTML(inst.UpdatedAt) + '</td>';
    tbody.appendChild(tr);
  }
}

loadPipelines();
setInterval(loadPipelines, 5000);
setInterval(refresh, 3000);
</script>
</body>
</html>
`
