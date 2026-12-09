// Reload the inbox when a message arrives or an ask changes, unless the person is writing an answer.
(() => {
  if (!document.querySelector("article, .muted") || document.querySelector("form.signin")) return;
  let stale = false;
  const writing = () => [...document.querySelectorAll("input[name=reply]")].some((i) => i.value !== "");
  const reload = () => (writing() ? (stale = true) : location.reload());
  document.addEventListener("input", () => { if (stale && !writing()) location.reload(); });
  const es = new EventSource("/api/events");
  es.addEventListener("message", reload);
  es.addEventListener("ask", reload);
})();
