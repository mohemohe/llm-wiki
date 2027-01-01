(function () {
  document.querySelectorAll("form[data-confirm]").forEach(function (form) {
    form.addEventListener("submit", function (event) {
      if (!window.confirm(form.dataset.confirm)) {
        event.preventDefault();
      }
    });
  });

  const body = document.getElementById("body");
  const preview = document.getElementById("preview");
  if (!body || !preview) return;
  const projectInput = document.querySelector('#page-form input[name="project"]');
  const project = projectInput ? projectInput.value : "";
  let timer = null;
  let seq = 0;

  async function updatePreview() {
    const current = ++seq;
    try {
      const res = await fetch("/preview", {
        method: "POST",
        headers: {
          "Content-Type": "application/x-www-form-urlencoded",
        },
        body: new URLSearchParams({ body: body.value, project: project }),
      });
      if (!res.ok) return;
      const html = await res.text();
      if (current === seq) preview.innerHTML = html;
    } catch (_) {
      // Preview is best-effort; saving still works without it.
    }
  }

  body.addEventListener("input", function () {
    clearTimeout(timer);
    timer = setTimeout(updatePreview, 300);
  });
  if (body.value.trim() !== "") updatePreview();
})();
