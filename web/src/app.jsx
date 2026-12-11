import React, { useEffect, useState } from "react";
import { createRoot } from "react-dom/client";
import "./style.css";

const emptyTarget = {
  dockerfile: "Dockerfile", build_context: ".", build_target: "", image: "",
  image_env: "DEPLOY_IMAGE", compose_service: "", health_url: "",
};
const emptyProject = {
  github_repository: "", compose_project: "", compose_file: "", enabled: true,
  ssh: false, rollback_safe: false, build_seconds: 0, ready_seconds: 0, targets: [{ ...emptyTarget }],
};
const states = {
  queued: "В очереди", running: "Выполняется", succeeded: "Готово", failed: "Ошибка", skipped: "Пропущен",
  pending: "Ожидает отправки", sent: "Отправлено",
  checkout: "Исходники", build: "Сборка", verify_branch: "Проверка ветки",
  deploy: "Запуск", healthcheck: "Проверка готовности", rollback: "Откат",
};

function Field({ label, value, onChange, ...attrs }) {
  return <label>{label}<input value={value} onChange={(event) => onChange(event.target.value)} {...attrs} /></label>;
}

function ProjectForm({ project, onSave, onClose }) {
  const [values, setValues] = useState(project);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const set = (key, value) => setValues((current) => ({ ...current, [key]: value }));
  const setTarget = (index, key, value) => setValues((current) => ({
    ...current,
    targets: current.targets.map((target, i) => i === index ? { ...target, [key]: value } : target),
  }));
  async function submit(event) {
    event.preventDefault();
    setBusy(true);
    setError("");
    try { await onSave(values); } catch (failure) { setError(failure.message); } finally { setBusy(false); }
  }
  return <section className="card">
    <div className="section-title"><h2>{project.id ? "Настройки проекта" : "Подключить репозиторий"}</h2><button onClick={onClose}>Закрыть</button></div>
    <form onSubmit={submit}>
      <div className="form-grid">
        <Field label="Репозиторий GitHub" placeholder="job4j/job3j_tracker" value={values.github_repository} onChange={(value) => set("github_repository", value)} required disabled={Boolean(values.id)} />
        <Field label="Проект Compose" placeholder="tracker" value={values.compose_project} onChange={(value) => set("compose_project", value)} required disabled={Boolean(values.id)} />
        <Field label="Файл Compose" placeholder="tracker.compose.yaml" value={values.compose_file} onChange={(value) => set("compose_file", value)} required />
      </div>
      <div className="checks">{[["enabled", "Автоматический выпуск"], ["ssh", "Клонировать через SSH"], ["rollback_safe", "Разрешить автоматический откат"]].map(([key, title]) =>
        <label key={key}><input type="checkbox" checked={values[key]} onChange={(event) => set(key, event.target.checked)} />{title}</label>)}</div>
      {values.targets.map((target, index) => <fieldset key={index}>
        <legend>{target.compose_service || "Сервис Compose"}</legend>
        <div className="form-grid">
          {[["compose_service", "Имя сервиса", true], ["image", "Имя образа", true], ["image_env", "Переменная образа", true],
            ["health_url", "URL проверки", true], ["dockerfile", "Dockerfile", false], ["build_context", "Контекст сборки", false],
            ["build_target", "Этап Dockerfile", false]].map(([key, title, required]) =>
            <Field key={key} label={title} value={target[key] ?? ""} onChange={(value) => setTarget(index, key, value)} required={required} />)}
        </div>
        {values.targets.length > 1 && <button type="button" onClick={() => set("targets", values.targets.filter((_, i) => i !== index))}>Убрать сервис</button>}
      </fieldset>)}
      <details><summary>Таймауты</summary><div className="form-grid">
        <Field label="Сборка, секунд" type="number" min="0" max="86400" value={values.build_seconds} onChange={(value) => set("build_seconds", Number(value))} />
        <Field label="Готовность, секунд" type="number" min="0" max="3600" value={values.ready_seconds} onChange={(value) => set("ready_seconds", Number(value))} />
      </div></details>
      {error && <p role="alert" className="error">{error}</p>}
      <div className="actions">
        {values.targets.length < 10 && <button type="button" onClick={() => set("targets", [...values.targets, { ...emptyTarget, image_env: "" }])}>Добавить сервис</button>}
        <button className="primary" disabled={busy}>{busy ? "Сохраняем…" : "Сохранить проект"}</button>
      </div>
    </form>
  </section>;
}

function App() {
  const [token, setToken] = useState("");
  const [login, setLogin] = useState("");
  const [projects, setProjects] = useState([]);
  const [selected, setSelected] = useState(null);
  const [editing, setEditing] = useState(null);
  const [hook, setHook] = useState(null);
  const [jobs, setJobs] = useState([]);
  const [jobLog, setJobLog] = useState(null);
  const [error, setError] = useState("");
  const [copyStatus, setCopyStatus] = useState("");

  async function api(path, options = {}, key = token) {
    const url = new URL(path.slice(1), document.baseURI);
    const response = await fetch(url, { ...options, headers: { Authorization: "Bearer " + key, "Content-Type": "application/json" } });
    if (!response.ok) {
      if (response.status === 401) throw new Error("Проверьте токен оператора.");
      if (response.status === 404) throw new Error("Журнал пока недоступен или уже удалён.");
      throw new Error((await response.text()).trim());
    }
    return response.headers.get("content-type")?.startsWith("application/json") ? response.json() : response.text();
  }
  async function signIn(event) {
    event.preventDefault();
    setError("");
    try {
      const entries = await api("/api/projects", {}, login);
      setProjects(entries);
      setSelected(entries[0]?.id ?? null);
      setToken(login);
      setLogin("");
    } catch (failure) { setError(failure.message); }
  }
  useEffect(() => {
    setJobs([]);
    setJobLog(null);
    setHook(null);
    setCopyStatus("");
    if (!selected || !token) return;
    let active = true;
    async function refresh() {
      try {
        const entries = await api(`/api/projects/${selected}/jobs`);
        if (active) setJobs(entries);
      } catch (failure) { if (active) setError(failure.message); }
    }
    refresh();
    const timer = setInterval(refresh, 3000);
    return () => { active = false; clearInterval(timer); };
  }, [selected, token]);

  async function save(values) {
    const { id, ...body } = values;
    const saved = await api(id ? `/api/projects/${id}` : "/api/projects", { method: id ? "PUT" : "POST", body: JSON.stringify(body) });
    setProjects((current) => [...current.filter((item) => item.id !== saved.id), saved]);
    setSelected(saved.id);
    setEditing(null);
  }
  async function showHook() {
    setError("");
    setCopyStatus("");
    if (hook) { setHook(null); return; }
    try { setHook(await api(`/api/projects/${selected}/webhook`)); } catch (failure) { setError(failure.message); }
  }
  async function showLog(id) {
    setError("");
    try { setJobLog({ id, text: await api(`/api/jobs/${id}/log`) }); } catch (failure) { setError(failure.message); }
  }
  const project = projects.find((item) => item.id === selected);
  return <main>
    <header><h1>Job4j Deploy</h1>{token && <button onClick={() => {
      setToken(""); setSelected(null); setProjects([]); setEditing(null); setError("");
    }}>Выйти</button>}</header>
    {error && <p className="error" role="alert">{error}</p>}
    {!token ? <section className="card login"><h2>Вход оператора</h2><form onSubmit={signIn}>
      <Field label="Токен доступа" type="password" autoComplete="off" value={login} onChange={setLogin} required />
      <button className="primary">Войти</button>
    </form></section> : <>
      <section className="card">
        <div className="section-title"><h2>Репозитории</h2><button className="primary" onClick={() => setEditing(emptyProject)}>Подключить репозиторий</button></div>
        <nav className="projects" aria-label="Репозитории">{projects.map((item) =>
          <button key={item.id} aria-pressed={item.id === selected} onClick={() => { setSelected(item.id); setEditing(null); setError(""); }}>
            <strong>{item.github_repository}</strong><span>{item.enabled ? "main" : "Приостановлен"}</span>
          </button>)}</nav>
        {!projects.length && <p>Подключённых репозиториев пока нет.</p>}
      </section>
      {editing && <ProjectForm key={editing.id ?? "new"} project={editing} onSave={save} onClose={() => setEditing(null)} />}
      {project && <section className="card">
        <div className="section-title"><h2>Выпуски <small>{project.github_repository}</small></h2>
          <div className="actions"><button onClick={() => setEditing(project)}>Настройки</button><button onClick={showHook}>{hook ? "Скрыть webhook" : "Показать webhook"}</button></div>
        </div>
        {hook && <div className="hook">
          <p>В GitHub откройте Settings → Webhooks. Выберите <code>application/json</code> и событие <code>push</code>.</p>
          {[["Payload URL", hook.url || new URL(hook.path.slice(1), document.baseURI).href], ["Secret", hook.secret]].map(([label, value]) =>
            <div key={label} className="copy"><label>{label}<input readOnly value={value} onFocus={(event) => event.target.select()} /></label>
              <button onClick={async () => {
                try { await navigator.clipboard.writeText(value); setCopyStatus(label + " скопирован"); }
                catch { setCopyStatus("Выделите значение в поле и скопируйте вручную."); }
              }}>Копировать</button></div>)}
          <span role="status">{copyStatus}</span>
        </div>}
        <div className="table"><table>
          <thead><tr><th>Коммит</th><th>Статус</th><th>Этап</th><th>Telegram</th><th>Время</th><th>Лог</th></tr></thead>
          <tbody>{jobs.map((job) => <React.Fragment key={job.id}><tr>
            <td><a href={`https://github.com/${project.github_repository}/commit/${job.sha}`} target="_blank" rel="noreferrer"><code>{job.sha.slice(0, 10)}</code></a></td>
            <td><span className={`status ${job.status}`}>{states[job.status] ?? job.status}</span></td><td>{states[job.stage] ?? job.stage}</td>
            <td>{states[job.notification] ?? "—"}</td><td>{new Date(job.created_at).toLocaleString("ru-RU")}</td>
            <td><button onClick={() => showLog(job.id)}>Открыть</button></td>
          </tr>{job.detail && <tr className="detail"><td colSpan="6">{job.detail}</td></tr>}</React.Fragment>)}</tbody>
        </table></div>
        {!jobs.length && <p>Пока нет выпусков. Push в <code>main</code> появится здесь.</p>}
        {jobLog && <div className="log"><div className="section-title"><h3>Лог выпуска #{jobLog.id}</h3>
          <div className="actions"><button onClick={() => showLog(jobLog.id)}>Обновить</button><button onClick={() => setJobLog(null)}>Закрыть</button></div>
        </div><pre>{jobLog.text}</pre></div>}
      </section>}
    </>}
  </main>;
}

createRoot(document.getElementById("root")).render(<App />);
