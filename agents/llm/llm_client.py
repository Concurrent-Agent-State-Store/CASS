"""Client for an OpenAI-compatible POST {base}/chat/completions endpoint."""
import http.client
import json
import urllib.error
import urllib.request
from typing import Dict, List, Optional

TEMPERATURE = 0.2
MAX_TOKENS = 150
MAX_RESPONSE_BYTES = 1 << 20


class LLMError(Exception):
    """The model call failed. Messages never contain the API key."""


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    """urllib would resend the Authorization header to whatever host a 3xx names."""

    def redirect_request(self, *args, **kwargs):
        return None


_OPENER = urllib.request.build_opener(_NoRedirect)

class LLMClient:
    def __init__(self, base_url: str, model: str, api_key: Optional[str] = None, timeout_s: float = 120.0):
        if not base_url.startswith(("http://", "https://")):
            raise ValueError("--llm-url must start with http:// or https://")
        self._url = base_url.rstrip("/") + "/chat/completions"
        self._model = model
        self._api_key = api_key
        self._timeout_s = timeout_s

    def __repr__(self) -> str:
        return "LLMClient(url=%r, model=%r)" % (self._url, self._model)

    def complete(self, messages: List[Dict[str, str]]) -> str:
        """Return the assistant message text. Raises LLMError on any failure."""
        payload = {"model": self._model, "messages": messages, "stream": False,
                   "temperature": TEMPERATURE, "max_tokens": MAX_TOKENS}
        headers = {"Content-Type": "application/json"}
        if self._api_key:
            headers["Authorization"] = "Bearer " + self._api_key
        req = urllib.request.Request(self._url, data=json.dumps(payload).encode(), headers=headers, method="POST")
        try:
            with _OPENER.open(req, timeout=self._timeout_s) as resp:
                raw = resp.read(MAX_RESPONSE_BYTES)
        except urllib.error.HTTPError as exc:
            exc.close()
            raise LLMError("model endpoint answered HTTP %d" % exc.code) from None
        except (urllib.error.URLError, http.client.HTTPException, OSError) as exc:
            raise LLMError("model endpoint unreachable: %s" % getattr(exc, "reason", exc)) from None
        except ValueError:
            # http.client rejects a bad header with a message that quotes the header value, which is the API key.
            raise LLMError("model request rejected locally; check LLM_API_KEY for stray whitespace") from None
        return _content(raw)


def _content(raw: bytes) -> str:
    try:
        content = json.loads(raw)["choices"][0]["message"]["content"]
    except (ValueError, KeyError, IndexError, TypeError):
        raise LLMError("unexpected response shape from the model endpoint") from None
    if not isinstance(content, str):
        raise LLMError("model returned no text content")
    return content
