// AutoHoster: helpers for the Files panel's upload form (PLANNING.md
// §4.2.1), polling and the live container log. Loaded from /static like htmx (the CSP allows no inline script).
// The server checks everything again; these checks only spare the user an
// upload that would be refused.
(function () {
  "use strict";

  function uploadFormOf(element) {
    if (element && element.id === "uploadForm") {
      return element;
    }
    return null;
  }

  function chosenFiles(form) {
    var files = [];
    form.querySelectorAll('input[type="file"]').forEach(function (input) {
      for (var index = 0; index < input.files.length; index++) {
        files.push(input.files[index]);
      }
    });
    return files;
  }

  // The path inside a chosen folder ("mysite/css/a.css"), else the name.
  function relativePath(file) {
    return file.webkitRelativePath || file.name;
  }

  function formatBytes(size) {
    var units = ["B", "KiB", "MiB", "GiB", "TiB"];
    var unit = 0;
    while (size >= 1024 && unit < units.length - 1) {
      size = size / 1024;
      unit++;
    }
    return (unit === 0 ? String(size) : size.toFixed(1)) + " " + units[unit];
  }

  function setNote(form, text) {
    var note = form.querySelector(".upload-note");
    if (note) {
      note.textContent = text;
    }
  }

  function limitProblem(form, files) {
    var maxFile = Number(form.dataset.maxFile);
    var maxTotal = Number(form.dataset.maxTotal);
    var maxFiles = Number(form.dataset.maxFiles);
    if (files.length === 0) {
      return "Choose a folder or files first.";
    }
    if (files.length > maxFiles) {
      return files.length + " files chosen; at most " + maxFiles + " per upload.";
    }
    var total = 0;
    for (var index = 0; index < files.length; index++) {
      if (files[index].size > maxFile) {
        return relativePath(files[index]) + " is larger than " + formatBytes(maxFile) + ".";
      }
      total += files[index].size;
    }
    if (total > maxTotal) {
      return "The files add up to " + formatBytes(total) + "; at most " + formatBytes(maxTotal) + " per upload.";
    }
    return "";
  }

  // Before sending: check the limits, and ask before Replace all.
  document.addEventListener("htmx:confirm", function (event) {
    var form = uploadFormOf(event.detail.elt);
    if (!form) {
      return;
    }
    var problem = limitProblem(form, chosenFiles(form));
    if (problem) {
      event.preventDefault();
      setNote(form, problem);
      return;
    }
    var replace = form.querySelector('input[name="mode"][value="replace"]');
    if (replace && replace.checked) {
      event.preventDefault();
      if (window.confirm("Replace all files? Afterwards the site folder holds only the uploaded files; everything else in it is deleted.")) {
        event.detail.issueRequest(true);
      }
    }
  });

  // Send every file with its path inside the chosen folder as its name.
  document.addEventListener("htmx:configRequest", function (event) {
    var form = uploadFormOf(event.detail.elt);
    if (!form || !event.detail.formData) {
      return;
    }
    var files = chosenFiles(form);
    event.detail.formData.delete("files");
    files.forEach(function (file) {
      event.detail.formData.append("files", file, relativePath(file));
    });
  });

  document.addEventListener("htmx:beforeSend", function (event) {
    var form = uploadFormOf(event.target);
    if (!form) {
      return;
    }
    var progress = form.querySelector(".upload-progress");
    if (progress) {
      progress.value = 0;
      progress.hidden = false;
    }
    form.querySelectorAll("button, input").forEach(function (control) {
      control.disabled = true;
    });
    setNote(form, "Uploading…");
  });

  document.addEventListener("htmx:xhr:progress", function (event) {
    var form = uploadFormOf(event.target);
    if (!form || !event.detail.lengthComputable || event.detail.total === 0) {
      return;
    }
    var progress = form.querySelector(".upload-progress");
    if (progress) {
      progress.value = Math.floor((event.detail.loaded / event.detail.total) * 100);
    }
    setNote(form, "Uploading… " + formatBytes(event.detail.loaded) + " of " + formatBytes(event.detail.total));
  });

  // A refused or failed upload that the server didn't answer with the
  // panel (network error, error page): give the form back.
  document.addEventListener("htmx:afterRequest", function (event) {
    var form = uploadFormOf(event.target);
    if (!form || !document.body.contains(form)) {
      return;
    }
    form.querySelectorAll("button, input").forEach(function (control) {
      control.disabled = false;
    });
    var progress = form.querySelector(".upload-progress");
    if (progress) {
      progress.hidden = true;
    }
    if (!event.detail.successful) {
      setNote(form, "The upload failed; nothing was changed. Check the connection and try again.");
    }
  });
})();

// Polling pauses while the tab is hidden (ROUTES.md §7): a polled request
// (hx-trigger="every …") is skipped, the next one runs once it's visible.
(function () {
  "use strict";

  document.addEventListener("htmx:beforeRequest", function (event) {
    var element = event.detail.elt;
    var trigger = element && element.getAttribute ? element.getAttribute("hx-trigger") || "" : "";
    if (document.hidden && trigger.indexOf("every ") === 0) {
      event.preventDefault();
    }
  });
})();

// The live container log keeps its newest lines only, and follows new
// lines while it's scrolled to the bottom.
(function () {
  "use strict";

  var MAX_LINES = 2000;

  document.addEventListener("htmx:sseBeforeMessage", function (event) {
    var log = event.target;
    if (!log || log.id !== "liveLog") {
      return;
    }
    log.dataset.atBottom = log.scrollHeight - log.scrollTop - log.clientHeight < 24 ? "yes" : "no";
  });

  document.addEventListener("htmx:sseMessage", function (event) {
    var log = event.target;
    if (!log || log.id !== "liveLog") {
      return;
    }
    while (log.childElementCount > MAX_LINES) {
      log.removeChild(log.firstElementChild);
    }
    if (log.dataset.atBottom !== "no") {
      log.scrollTop = log.scrollHeight;
    }
  });
})();
