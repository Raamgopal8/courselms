(function () {
  var AUTH_KEYS = [
    "authToken",
    "userUid",
    "userRole",
    "userEmail",
    "userName",
    "user",
    "userAllocations",
    "encryptedGradeToken",
    "chapterUnlockStatus"
  ];

  function clearAuthAndRedirect404() {
    try {
      for (var i = 0; i < AUTH_KEYS.length; i++) {
        localStorage.removeItem(AUTH_KEYS[i]);
      }
    } catch (e) {}
    window.location.replace("/404");
  }

  function isTokenFormatValid(token) {
    if (!token || typeof token !== "string") return false;
    var parts = token.split(".");
    if (parts.length !== 3) return false;
    try {
      var payloadJson = atob(parts[1].replace(/-/g, "+").replace(/_/g, "/"));
      var payload = JSON.parse(payloadJson);
      if (payload && typeof payload.exp === "number") {
        var nowSec = Math.floor(Date.now() / 1000);
        if (payload.exp <= nowSec) {
          return false;
        }
      }
      return true;
    } catch (e) {
      return false;
    }
  }

  function verifySession() {
    var token = null;
    var role = null;
    try {
      token = localStorage.getItem("authToken");
      role = localStorage.getItem("userRole");
    } catch (e) {
      clearAuthAndRedirect404();
      return;
    }

    var normalizedRole = (role || "").trim().toLowerCase();
    var path = window.location.pathname || "";
    var isParentRoute = path.indexOf("/parent") === 0;
    var isTutorRoute = path.indexOf("/tutor") === 0;
    var roleAllowed = isParentRoute
      ? normalizedRole === "parent"
      : isTutorRoute
      ? normalizedRole === "tutor"
      : normalizedRole === "recorded";

    if (!token || !roleAllowed || !isTokenFormatValid(token)) {
      clearAuthAndRedirect404();
      return;
    }

    // Asynchronous backend verification against /api/v1/auth/me
    var isLocalHost =
      window.location.hostname === "localhost" ||
      window.location.hostname === "127.0.0.1";
    var apiBase =
      window.__API_BASE_URL__ ||
      (isLocalHost ? "http://localhost:8080" : "https://backend-wa0s.onrender.com");
    fetch(apiBase + "/api/v1/auth/me", {
      method: "GET",
      headers: {
        Authorization: "Bearer " + token,
        "Content-Type": "application/json"
      }
    })
      .then(function (res) {
        if (res.status === 401 || res.status === 403) {
          clearAuthAndRedirect404();
        }
      })
      .catch(function () {
        // Keep active if backend is temporarily unreachable while JWT is locally valid
      });
  }

  // Run immediately before page paint
  verifySession();

  // Re-verify if page is restored from browser back/forward history (bfcache)
  window.addEventListener("pageshow", function (event) {
    if (event.persisted) {
      verifySession();
    } else {
      var token = localStorage.getItem("authToken");
      if (!token || !isTokenFormatValid(token)) {
        clearAuthAndRedirect404();
      }
    }
  });
})();
