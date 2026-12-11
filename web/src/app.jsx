import React, { useEffect, useRef, useState } from "react";
import { createRoot } from "react-dom/client";
import "./style.css";

const states = {
  queued: "В очереди", running: "Выполняется", succeeded: "Готово", failed: "Ошибка", skipped: "Пропущен",
  checkout: "Исходники", build: "Сборка", verify_branch: "Проверка ветки",
  deploy: "Запуск", healthcheck: "Проверка готовности", rollback: "Откат",
};

function Field({ label, value, onChange, ...attrs }) {
  return <label>{label}<input value={value} onChange={(event) => onChange(event.target.value)} {...attrs} /></label>;
}

function ProjectForm({ onSave, onClose }) {
  const [name, setName] = useState("");
  const [repository, setRepository] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  async function submit(event) {
    event.preventDefault();
    setBusy(true);
    setError("");
    try {
      await onSave({ name: name.trim(), repository_ssh: repository.trim() });
    } catch (failure) {
      setError(failure.message);
    } finally {
      setBusy(false);
    }
  }

  return <section className="card">
    <div className="section-title"><h2>Подключить репозиторий</h2><button onClick={onClose}>Закрыть</button></div>
    <form onSubmit={submit} aria-busy={busy}>
      <div className="form-grid">
        <Field label="Имя проекта" placeholder="CodeShare" value={name} onChange={setName} maxLength={100} autoFocus required />
        <Field label="SSH-ссылка на репозиторий" placeholder="git@github.com:job4j/job4j_codeshare.git"
          value={repository} onChange={setRepository} autoCapitalize="off" spellCheck={false} required />
      </div>
      {error && <p role="alert" className="error">{error}</p>}
      <div className="actions form-actions">
        <button className="primary" disabled={busy}>{busy ? "Сохраняем…" : "Сохранить проект"}</button>
      </div>
    </form>
  </section>;
}

async function api(token, path, options = {}) {
  const url = new URL(path.slice(1), document.baseURI);
  const response = await fetch(url, {
    ...options,
    headers: { Authorization: "Bearer " + token, "Content-Type": "application/json" },
  });
  if (!response.ok) {
    if (response.status === 401) throw new Error("Проверьте токен оператора.");
    const failure = new Error((await response.text()).trim());
    failure.status = response.status;
    throw failure;
  }
  return response.headers.get("content-type")?.startsWith("application/json") ? response.json() : response.text();
}

function activeJob(job) {
  return job?.status === "queued" || job?.status === "running";
}

function RunButton({ disabled, running, onRun }) {
  return <button className="primary" type="button" disabled={disabled || running} onClick={onRun}>
    {running ? "Запуск…" : <><span aria-hidden="true">▶</span> Run</>}
  </button>;
}

function Log({ title, text, empty }) {
  const panel = useRef(null);
  const follow = useRef(true);
  useEffect(() => {
    if (follow.current && panel.current) panel.current.scrollTop = panel.current.scrollHeight;
  }, [text]);
  return <div className="log">
    <h3>{title}</h3>
    <pre ref={panel} tabIndex={0} aria-label={title} onScroll={(event) => {
      const area = event.currentTarget;
      follow.current = area.scrollHeight - area.clientHeight - area.scrollTop < 24;
    }}>{text || empty}</pre>
  </div>;
}

function ProjectRuns({ project, token, onBusyChange, launchError, clearLaunchError }) {
  const [jobs, setJobs] = useState([]);
  const [selectedJob, setSelectedJob] = useState(null);
  const [buildLog, setBuildLog] = useState("");
  const [containerLog, setContainerLog] = useState("");
  const [error, setError] = useState("");
  const [pollError, setPollError] = useState("");
  const [containerError, setContainerError] = useState("");
  const [busy, setBusy] = useState(false);
  const [refresh, setRefresh] = useState(0);

  useEffect(() => {
    const controller = new AbortController();
    const options = { signal: controller.signal };
    let timer;
    setBuildLog("");

    async function poll() {
      try {
        const entries = await api(token, `/api/projects/${project.id}/jobs`, options);
        if (controller.signal.aborted) return;
        const latest = entries[0];
        setJobs(entries);
        onBusyChange(project.id, activeJob(latest));
        const viewed = selectedJob ?? latest?.id;
        if (viewed) {
          const build = await api(token, `/api/jobs/${viewed}/log?tail=1`, options)
            .catch((failure) => {
              if (failure.status === 404) return "Лог этого запуска уже недоступен.";
              throw failure;
            });
          if (!controller.signal.aborted) setBuildLog(build);
        }
        if (project.repository_ssh && latest && (latest.stage === "deploy" || !activeJob(latest)) && !selectedJob) {
          try {
            const output = await api(token, `/api/projects/${project.id}/logs`, options);
            if (!controller.signal.aborted) {
              setContainerLog(output);
              setContainerError("");
            }
          } catch (failure) {
            if (!controller.signal.aborted) setContainerError(failure.message);
          }
        } else if (!controller.signal.aborted) {
          setContainerLog("");
          setContainerError("");
        }
        if (!controller.signal.aborted) setPollError("");
      } catch (failure) {
        if (!controller.signal.aborted) setPollError(failure.message);
      } finally {
        if (!controller.signal.aborted) timer = setTimeout(poll, 1000);
      }
    }

    poll();
    return () => { controller.abort(); clearTimeout(timer); };
  }, [token, project.id, selectedJob, refresh, onBusyChange]);

  async function run() {
    setBusy(true);
    setError("");
    clearLaunchError(project.id);
    try {
      const { job_id: id } = await api(token, `/api/projects/${project.id}/run`, { method: "POST" });
      setJobs((current) => current.some((entry) => entry.id === id) ? current :
        [{ id, status: "queued", stage: "queued", sha: "" }, ...current]);
      onBusyChange(project.id, true);
      setSelectedJob(null);
      setRefresh((value) => value + 1);
    } catch (failure) {
      setError(failure.message);
    } finally {
      setBusy(false);
    }
  }

  const latest = jobs[0];
  const viewed = jobs.find((entry) => entry.id === selectedJob) ?? latest;
  return <section className="card">
    <div className="section-title">
      <h2>{project.name || project.github_repository}<small>{project.repository_ssh || project.github_repository}</small></h2>
      <RunButton disabled={!project.enabled} running={busy || activeJob(latest)} onRun={run} />
    </div>
    {(error || launchError) && <Log title="Ошибка запуска" text={error || launchError} />}
    {pollError && <Log title="Ошибка чтения журнала запуска" text={pollError} />}
    {viewed ? <>
      <div className="run-status" aria-live="polite">
        <span className={`status ${viewed.status}`}>{states[viewed.status] ?? viewed.status}</span>
        {viewed.stage !== viewed.status && <span>{states[viewed.stage] ?? viewed.stage}</span>}
        {viewed.sha && <a href={`https://github.com/${project.github_repository}/commit/${viewed.sha}`} target="_blank" rel="noreferrer">
          <code>{viewed.sha.slice(0, 10)}</code>
        </a>}
        {selectedJob && <button onClick={() => setSelectedJob(null)}>К текущему запуску</button>}
      </div>
      {viewed.detail && <p>{viewed.detail}</p>}
      <Log key={viewed.id} title={`Лог запуска #${viewed.id}`} text={buildLog} empty="Ожидаем вывод…" />
      {containerLog && <Log title="Логи контейнеров" text={containerLog} />}
      {containerError && <Log title="Ошибка чтения логов контейнеров" text={containerError} />}
      {jobs.length > 1 && <details>
        <summary>История запусков</summary>
        <ul className="history">{jobs.map((entry) => <li key={entry.id}>
          <button onClick={() => setSelectedJob(entry.id)}>#{entry.id} · {states[entry.status] ?? entry.status}</button>
          {entry.created_at && <time dateTime={entry.created_at}>{new Date(entry.created_at).toLocaleString("ru-RU")}</time>}
        </li>)}</ul>
      </details>}
    </> : <p>Пока нет запусков.</p>}
  </section>;
}

function App() {
  const [token, setToken] = useState("");
  const [login, setLogin] = useState("");
  const [projects, setProjects] = useState([]);
  const [selected, setSelected] = useState(null);
  const [adding, setAdding] = useState(false);
  const [error, setError] = useState("");
  const [launchErrors, setLaunchErrors] = useState({});
  const [busy, setBusy] = useState({});
  const [refreshKey, setRefreshKey] = useState(0);

  const setProjectBusy = React.useCallback((id, running) => {
    setBusy((current) => current[id] === running ? current : { ...current, [id]: running });
  }, []);
  function clearLaunchError(id) {
    setLaunchErrors((current) => ({ ...current, [id]: "" }));
  }

  async function signIn(event) {
    event.preventDefault();
    setError("");
    try {
      const entries = await api(login, "/api/projects");
      setProjects(entries);
      setSelected(entries[0]?.id ?? null);
      setToken(login);
      setLogin("");
    } catch (failure) {
      setError(failure.message);
    }
  }

  async function save(values) {
    const saved = await api(token, "/api/projects", { method: "POST", body: JSON.stringify(values) });
    setProjects((current) => [...current, saved]);
    setSelected(saved.id);
    setAdding(false);
  }

  async function runFromList(project) {
    setSelected(project.id);
    setAdding(false);
    clearLaunchError(project.id);
    setProjectBusy(project.id, true);
    try {
      await api(token, `/api/projects/${project.id}/run`, { method: "POST" });
      setRefreshKey((value) => value + 1);
    } catch (failure) {
      setProjectBusy(project.id, false);
      setLaunchErrors((current) => ({ ...current, [project.id]: failure.message }));
    }
  }

  const project = projects.find((item) => item.id === selected);
  return <main>
    <header><h1>Job4j Deploy</h1>{token && <button onClick={() => {
      setToken(""); setSelected(null); setProjects([]); setAdding(false); setBusy({}); setError(""); setLaunchErrors({});
    }}>Выйти</button>}</header>
    {error && <p className="error" role="alert">{error}</p>}
    {!token ? <section className="card login"><h2>Вход оператора</h2><form onSubmit={signIn}>
      <Field label="Токен доступа" type="password" autoComplete="off" value={login} onChange={setLogin} required />
      <button className="primary">Войти</button>
    </form></section> : <>
      <section className="card">
        <div className="section-title"><h2>Репозитории</h2>{!adding && <button className="primary" onClick={() => setAdding(true)}>Подключить репозиторий</button>}</div>
        <nav className="projects" aria-label="Репозитории">
          {projects.map((item) => <div key={item.id} className="project-row">
            <button type="button" className="project-link" aria-pressed={item.id === selected}
              onClick={() => { setSelected(item.id); setAdding(false); setError(""); }}>
              <strong>{item.name || item.github_repository}</strong>
              {item.name && <span>{item.github_repository}</span>}
            </button>
            <RunButton disabled={!item.enabled} running={item.id === selected && Boolean(busy[item.id])} onRun={() => runFromList(item)} />
          </div>)}
        </nav>
        {!projects.length && <p>Подключённых репозиториев пока нет.</p>}
      </section>
      {adding && <ProjectForm onSave={save} onClose={() => setAdding(false)} />}
      {project && !adding && <ProjectRuns key={`${project.id}:${refreshKey}`} project={project} token={token} onBusyChange={setProjectBusy}
        launchError={launchErrors[project.id]} clearLaunchError={clearLaunchError} />}
    </>}
  </main>;
}

createRoot(document.getElementById("root")).render(<App />);
