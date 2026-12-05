"""The base of every generated model: a key the server adds is kept, never an error (the server adds fields to an answer,
never takes one away)."""

from pydantic import BaseModel, ConfigDict


class Model(BaseModel):
    model_config = ConfigDict(extra="allow", populate_by_name=True)
