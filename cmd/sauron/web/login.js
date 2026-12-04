'use strict';
const form = document.getElementById('login');
const err = document.getElementById('err');
const btn = document.getElementById('go');

form.addEventListener('submit', async (e) => {
  e.preventDefault();
  err.hidden = true;
  btn.disabled = true;
  btn.textContent = 'Checking…';
  try {
    const r = await fetch('/api/login', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ username: form.username.value, password: form.password.value }),
    });
    const j = await r.json().catch(() => ({}));
    if (!r.ok) throw new Error(j.error || 'Sign in failed.');
    location.replace('/');
  } catch (x) {
    err.textContent = x.message;
    err.hidden = false;
    form.password.select();
  } finally {
    btn.disabled = false;
    btn.textContent = 'Sign in';
  }
});
