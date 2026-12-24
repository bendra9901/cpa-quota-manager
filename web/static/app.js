// Hover and keyboard readout for the server-rendered charts.
(() => {
  const L = 44, R = 12;
  function setup(plot) {
    if (plot.dataset.ready) return;
    plot.dataset.ready = "1";
    const data = JSON.parse(plot.dataset.chart), n = data.t.length;
    const svg = plot.querySelector("svg"), W = svg.viewBox.baseVal.width, cross = plot.querySelector(".cross"), tip = plot.querySelector(".tip");
    const filled = data.t.map((_, i) => i).filter(i => data.s.some(s => s.v[i] !== null));
    if (!filled.length) return;
    let cur = -1;
    const show = i => {
      cur = i;
      const x = L + (i + 0.5) / n * (W - L - R);
      cross.setAttribute("x1", x); cross.setAttribute("x2", x); cross.setAttribute("visibility", "visible");
      const time = document.createElement("time");
      time.textContent = new Date(data.t[i]).toLocaleString([], { day: "2-digit", month: "short", hour: "2-digit", minute: "2-digit" });
      const rows = data.s.filter(s => s.v[i] !== null).map(s => {
        const row = document.createElement("div"), key = document.createElement("i"), val = document.createElement("b"), name = document.createElement("span");
        key.className = "key s" + s.c; val.textContent = s.v[i].toFixed(1) + "%"; name.textContent = s.n;
        row.append(key, val, name);
        return row;
      });
      tip.replaceChildren(time, ...rows);
      tip.hidden = false;
      const px = x / W * svg.clientWidth, w = tip.offsetWidth;
      tip.style.left = Math.max(0, px + w + 16 > svg.clientWidth ? px - w - 12 : px + 12) + "px";
    };
    const hide = () => { cur = -1; tip.hidden = true; cross.setAttribute("visibility", "hidden"); };
    const nearest = i => filled.reduce((a, b) => Math.abs(b - i) < Math.abs(a - i) ? b : a);
    svg.addEventListener("pointermove", e => {
      const box = svg.getBoundingClientRect();
      show(nearest(((e.clientX - box.left) / box.width * W - L) / (W - L - R) * n - 0.5));
    });
    svg.addEventListener("pointerleave", hide);
    svg.addEventListener("focus", () => cur < 0 && show(filled[filled.length - 1]));
    svg.addEventListener("blur", hide);
    svg.addEventListener("keydown", e => {
      const step = { ArrowLeft: -1, ArrowRight: 1 }[e.key];
      if (!step) return;
      e.preventDefault();
      const at = filled.indexOf(cur);
      show(filled[Math.min(filled.length - 1, Math.max(0, at + step))]);
    });
  }
  const scan = () => document.querySelectorAll("[data-chart]").forEach(setup);
  scan();
  document.addEventListener("htmx:afterSettle", scan);
})();
