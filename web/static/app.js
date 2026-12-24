// 차트를 그리고, 화면이 갱신되고 있는지 지켜본다. 상태 판단은 서버가 한다.
(function () {
  "use strict";

  const OUTDATED_MS = 30000; // 서버는 늦어도 15초마다 보낸다
  const main = document.querySelector("main");
  const status = document.getElementById("status");
  const connection = document.getElementById("connection");
  const announcer = document.getElementById("announcer");
  const seconds = Number(main.dataset.seconds);

  const timezone = supportedTimezone(main.dataset.timezone);
  const clock = format({ hour: "2-digit", minute: "2-digit" });
  const day = format({ month: "numeric", day: "numeric" });
  const full = format({ month: "numeric", day: "numeric", hour: "2-digit", minute: "2-digit", second: "2-digit" });

  function supportedTimezone(name) {
    try {
      uPlot.tzDate(new Date(), name);
      return name;
    } catch {
      return "UTC";
    }
  }

  function format(options) {
    const f = new Intl.DateTimeFormat("ko-KR", { timeZone: timezone, hourCycle: "h23", ...options });
    return (unix) => f.format(new Date(unix * 1000));
  }

  function formatValue(unit, v) {
    if (v == null) return "-";
    if (unit === "percent") return v.toFixed(1) + " %";
    const units = ["B", "KiB", "MiB", "GiB", "TiB"];
    let i = 0;
    while (v >= 1023.95 && i < units.length - 1) {
      v /= 1024;
      i++;
    }
    return v.toFixed(i === 0 ? 0 : 1) + " " + units[i] + (unit === "bytes" ? "/s" : ""); // size는 속도가 아니다
  }

  const charts = [...document.querySelectorAll("figure[data-series]")].map((figure) => ({
    unit: figure.dataset.unit,
    specs: JSON.parse(figure.dataset.series),
    box: figure.querySelector(".plot"),
    summary: figure.querySelector(".chart-summary"),
    error: figure.querySelector(".chart-error"),
    plot: null,
    lines: [], // 그릴 선: {name, dash, values}
    times: [],
    range: [0, 1],
    loadedAt: "",
  }));
  if (timezone !== main.dataset.timezone) {
    for (const c of document.querySelectorAll("figure[data-series] figcaption")) c.textContent += " (UTC)";
  }

  // 앞뒤가 모두 비어 있는 점은 선으로 그려지지 않으므로 점으로 표시한다.
  function isolatedPoints(u, series, show) {
    if (show) return null;
    const v = u.data[series];
    const found = [];
    for (let i = 0; i < v.length; i++) {
      if (v[i] != null && v[i - 1] == null && v[i + 1] == null) found.push(i);
    }
    return found;
  }

  function draw(chart) {
    if (chart.times.length === 0) return;
    const data = [chart.times, ...chart.lines.map((l) => l.values)];
    if (chart.plot && chart.plot.series.length === data.length) {
      chart.plot.setData(data);
      return;
    }
    if (chart.plot) chart.plot.destroy();

    const css = getComputedStyle(document.documentElement);
    const color = (name) => css.getPropertyValue(name).trim();
    const axis = { stroke: color("--text"), grid: { stroke: color("--grid"), width: 1 }, ticks: { stroke: color("--grid"), width: 1 } };
    const value = (_, v) => formatValue(chart.unit, v);
    chart.plot = new uPlot(
      {
        width: chart.box.clientWidth,
        height: 200,
        tzDate: (unix) => uPlot.tzDate(new Date(unix * 1000), timezone),
        scales: {
          x: { range: () => chart.range },
          y: { range: (_, __, max) => (chart.unit === "percent" ? [0, 100] : [0, max > 0 ? max * 1.1 : 1]) },
        },
        axes: [
          { ...axis, space: 60, values: (_, splits) => splits.map(seconds > 86400 ? day : clock) },
          { ...axis, size: chart.unit === "percent" ? 60 : 90, values: (_, splits) => splits.map((v) => formatValue(chart.unit, v)) },
        ],
        cursor: { drag: { x: false, y: false } },
        series: [
          { label: "시각", value: (_, v) => (v == null ? "-" : full(v)) },
          ...chart.lines.map((line, i) => ({
            label: line.name,
            value,
            stroke: color(i === 0 ? "--line-1" : "--line-2"),
            width: 2,
            dash: line.dash ? [6, 4] : undefined,
            spanGaps: false,
            points: { filter: isolatedPoints },
          })),
        ],
        legend: { markers: { dash: (_, i) => (i > 0 && chart.lines[i - 1].dash ? "dashed" : "solid") } },
      },
      data,
      chart.box,
    );
  }

  function describe(chart) {
    const parts = chart.lines.map((line) => {
      const present = line.values.flatMap((v, i) => (v == null ? [] : [i]));
      if (present.length === 0) return "";
      const last = present[present.length - 1];
      const average = present.reduce((sum, i) => sum + line.values[i], 0) / present.length;
      const show = (v) => formatValue(chart.unit, v);
      const at = (seconds > 86400 ? full : clock)(chart.times[last]);
      const maximum = Math.max(...present.map((i) => line.max[i]));
      return `${line.name}: 평균 ${show(average)}, 최대 ${show(maximum)}, 최근 ${show(line.values[last])}(${at}), 데이터 없는 구간 ${countGaps(line.values)}곳`;
    });
    const text = parts.filter((p) => p !== "").join(" / ");
    chart.summary.textContent = text || "이 기간에 데이터가 없습니다";
  }

  // 양 끝의 한 칸은 아직 다 모이지 않은 구간일 수 있어 세지 않는다.
  function countGaps(values) {
    let gaps = 0;
    for (let i = 0; i < values.length; i++) {
      if (values[i] != null || (i > 0 && values[i - 1] == null)) continue;
      let end = i;
      while (end < values.length && values[end] == null) end++;
      const atEdge = i === 0 || end === values.length;
      if (!atEdge || end - i > 1) gaps++;
    }
    return gaps;
  }

  async function query(spec, from, to, retry) {
    const iso = (unix) => new Date(unix * 1000).toISOString();
    const params = new URLSearchParams({ host: main.dataset.host, metric: spec.metric, label: spec.label, from: iso(from), to: iso(to) });
    const response = await fetch("/api/v1/query?" + params, { signal: AbortSignal.timeout(10000) });
    if (response.status === 404) return null; // 아직 저장된 적이 없는 지표
    if (response.status === 503 && retry) {
      await new Promise((resolve) => setTimeout(resolve, 1000));
      return query(spec, from, to, false);
    }
    if (!response.ok) throw new Error("status " + response.status);
    return response.json();
  }

  let loading = false;
  let step = 0; // 마지막 응답의 집계 간격
  let loadedBucket = null; // 마지막으로 읽은 저장 시각이 속한 구간
  let loadedTo = 0;

  // 새로 저장된 값이 차트에 반영될 때만 다시 읽는다. 저장이 멈췄으면 가끔
  // 다시 그려 오른쪽이 비어 가는 것을 보여준다.
  async function loadCharts() {
    const data = status.firstElementChild.dataset;
    const interval = Number(data.interval); // 첫 보고를 받은 뒤에 바뀔 수 있다
    const bucket = () => Math.floor(Number(data.saved) / (step || interval));
    const to = Number(data.now) + 1;
    const recent = to - loadedTo < Math.max(3 * step, 60);
    if (loading || document.hidden || (bucket() === loadedBucket && recent)) return;
    loading = true;
    const from = to - seconds;
    let failed = false;
    for (const chart of charts) {
      try {
        const lines = [];
        let times = [from, to];
        for (const spec of chart.specs) {
          const result = await query(spec, from, to, true); // 조회 상한을 차지하지 않게 하나씩 보낸다
          if (!result) continue;
          step = result.step_seconds;
          times = result.t;
          lines.push({ name: spec.name, dash: spec.dash, values: result.avg, max: result.max });
          if (spec.peak && step > interval) lines.push({ name: "구간 최대", dash: true, values: result.max, max: result.max, peak: true });
        }
        if (lines.length === 0) lines.push({ name: chart.specs[0].name, dash: false, values: [null, null], max: [null, null] });
        Object.assign(chart, { times, lines, range: [from, to] });
        draw(chart);
        chart.loadedAt = data.clock;
        describe({ ...chart, lines: lines.filter((l) => !l.peak) });
        chart.error.textContent = "";
      } catch (error) {
        console.error(error);
        failed = true;
        chart.error.textContent = "차트 갱신 실패." + (chart.loadedAt ? ` ${chart.loadedAt}까지의 데이터입니다` : "");
      }
    }
    loadedBucket = failed ? null : bucket();
    loadedTo = to;
    loading = false;
  }

  const resizes = new ResizeObserver((entries) => {
    for (const entry of entries) {
      const chart = charts.find((c) => c.box === entry.target);
      if (chart.plot && entry.contentRect.width > 0) chart.plot.setSize({ width: entry.contentRect.width, height: 200 });
    }
  });
  for (const chart of charts) resizes.observe(chart.box);

  matchMedia("(prefers-color-scheme: dark)").addEventListener("change", () => {
    for (const chart of charts) {
      if (chart.plot) chart.plot.destroy();
      chart.plot = null;
      draw(chart);
    }
  });

  let shown = null; // 마지막으로 처리한 상태 영역
  let shownAt = 0;
  let live = false;

  function check() {
    const current = status.firstElementChild;
    if (current !== shown) {
      shown = current;
      shownAt = Date.now();
      loadCharts();
    }
    const outdated = Date.now() - shownAt > OUTDATED_MS;
    status.classList.toggle("outdated", outdated);
    const text = outdated
      ? `갱신이 끊겼습니다. 아래 값은 ${current.dataset.clock} 기준입니다. 다른 탭을 닫거나 '지금 갱신'을 누르세요.`
      : live ? "실시간 연결됨" : "실시간 연결 안 됨";
    setText(connection, text);
    setText(announcer, outdated ? text : current.dataset.summary + ". " + text);
  }

  // 같은 문구를 다시 넣으면 화면 낭독기가 또 읽을 수 있다.
  function setText(element, text) {
    if (element.textContent !== text) element.textContent = text;
  }

  for (const [event, value] of [["htmx:sseMessage", true], ["htmx:sseError", false]]) {
    document.body.addEventListener(event, () => {
      live = value;
      check();
    });
  }
  document.body.addEventListener("htmx:afterRequest", check);
  document.addEventListener("visibilitychange", () => {
    check();
    loadCharts();
  });
  setInterval(check, 1000);
  check();
})();
